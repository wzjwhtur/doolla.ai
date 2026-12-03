package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	doolla "doolla.ai/sdk"
	"doolla.ai/sdk/access"
	"doolla.ai/sdk/accessadmin"
)

// Exercise a fresh binary's embedded console, including its prefix-relative
// assets and API, in Chrome. Only the assertion script is added to the page.
func TestPolicyConsoleBrowser(t *testing.T) {
	chrome := os.Getenv("CHROME_BIN")
	if chrome == "" {
		t.Skip("set CHROME_BIN to run the browser integration test")
	}
	for _, tc := range []struct {
		name, lang, size string
		small            bool
	}{
		{"desktop", "en", "1200,850", false}, {"mobile", "zh-CN", "390,830", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := access.OpenStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			agent, err := doolla.NewAgent(&doolla.MockModel{Response: "ok"}, "")
			if err != nil {
				t.Fatal(err)
			}
			resolver := func(w http.ResponseWriter, r *http.Request) (doolla.User, error) {
				c, err := r.Cookie("test_operator")
				if err != nil || c.Value != "editor" {
					return doolla.User{ID: "staff", Groups: []string{"user"}}, nil
				}
				return doolla.User{ID: "sue", Groups: []string{"policy-admin"}}, nil
			}
			managed := doolla.NewServerWithOptions(agent, resolver, doolla.ServerOptions{Admin: accessadmin.New(store)})
			gateway := http.NewServeMux()
			const prefix = "/enterprise/doolla"
			gateway.HandleFunc("GET /verify", func(w http.ResponseWriter, r *http.Request) {
				http.SetCookie(w, &http.Cookie{Name: "test_operator", Value: "editor", Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
				http.Redirect(w, r, prefix+"/admin/?locale="+tc.lang, http.StatusFound)
			})
			done := make(chan string, 1)
			gateway.HandleFunc("POST /report", func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
				if err != nil {
					t.Error(err)
				}
				select {
				case done <- string(body):
				default:
				}
			})
			gateway.HandleFunc("GET "+prefix+"/admin/browser-probe.js", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
				fmt.Fprintf(w, "const narrow=%t, expectedLanguage=%q;\n", tc.small, tc.lang)
				io.WriteString(w, adminBrowserProbe)
			})
			gateway.Handle(prefix+"/", http.StripPrefix(prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/admin/" {
					managed.ServeHTTP(w, r)
					return
				}
				out := httptest.NewRecorder()
				managed.ServeHTTP(out, r)
				for key, vals := range out.Header() {
					w.Header()[key] = vals
				}
				w.WriteHeader(out.Code)
				html := strings.Replace(out.Body.String(), "</body>", `<script type="module" src="./browser-probe.js"></script></body>`, 1)
				io.WriteString(w, html)
			})))
			srv := httptest.NewServer(gateway)
			t.Cleanup(srv.Close)
			ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			defer cancel()
			if tc.small {
				profile := openTestBrowser(t, chrome, "about:blank", "--remote-debugging-port=0")
				emulateMobile(t, profile, srv.URL+"/verify")
			} else {
				openTestBrowser(t, chrome, srv.URL+"/verify", "--window-size="+tc.size)
			}
			select {
			case msg := <-done:
				if msg != "passed" {
					t.Fatal(msg)
				}
			case <-ctx.Done():
				t.Fatal("Chrome did not return an acceptance result:", ctx.Err())
			}
			revisions, err := store.History()
			if err != nil || len(revisions) != 4 || revisions[0].Actor != "sue" || revisions[0].Operation != "rollback" || revisions[0].RestoredFrom != 0 || revisions[1].RestoredFrom != 1 {
				t.Fatalf("published/rollback history = %#v, %v", revisions, err)
			}
		})
	}
}

// Desktop Chrome imposes a 500 CSS-pixel minimum on normal windows. Ask the
// isolated test browser to emulate a device before navigating to the real page.
func emulateMobile(t *testing.T, profile, pageURL string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	var endpoint string
	for endpoint == "" {
		port, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
		if err == nil {
			apiURL := "http://127.0.0.1:" + strings.SplitN(string(port), "\n", 2)[0] + "/json/list"
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				var tabs []struct{ Type, WebSocketDebuggerURL string }
				err = json.NewDecoder(resp.Body).Decode(&tabs)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				for _, tab := range tabs {
					if tab.Type == "page" {
						endpoint = tab.WebSocketDebuggerURL
						break
					}
				}
			}
		}
		if endpoint == "" {
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(25 * time.Millisecond):
			}
		}
	}
	conn, _, err := websocket.Dial(ctx, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	for index, cmd := range []struct {
		method string
		params any
	}{
		{"Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 830, "deviceScaleFactor": 1, "mobile": true}},
		{"Page.navigate", map[string]string{"url": pageURL}},
	} {
		id := index + 1
		if err := wsjson.Write(ctx, conn, map[string]any{"id": id, "method": cmd.method, "params": cmd.params}); err != nil {
			t.Fatal(err)
		}
		for {
			var reply struct {
				ID     int
				Error  json.RawMessage
				Result struct{ ErrorText string }
			}
			if err := wsjson.Read(ctx, conn, &reply); err != nil {
				t.Fatal(err)
			}
			if reply.ID != id {
				continue
			}
			if len(reply.Error) > 0 || reply.Result.ErrorText != "" {
				t.Fatalf("%s: %s %s", cmd.method, reply.Error, reply.Result.ErrorText)
			}
			break
		}
	}
}

const adminBrowserProbe = `
const $=id=>document.getElementById(id);
const sleep=ms=>new Promise(resolve=>setTimeout(resolve,ms));
const check=(ok,why)=>{if(!ok) throw Error(why)};
const waitFor=async(fn,why)=>{for(let n=0;n<300;n++){if(fn()) return; await sleep(10)} throw Error(why+' | '+$('notice').textContent+' | '+$('edit-error').textContent)};
const press=id=>$(id).click();
const form=()=>$('edit-form');
const set=(el,value,kind='input')=>{el.value=value;el.dispatchEvent(new Event(kind,{bubbles:true}))};
const nav=async name=>{document.querySelector('a[href="#'+name+'"]').click();await waitFor(()=>!$(name).hidden,'navigation '+name)};
const submitEdit=async()=>{form().requestSubmit();await waitFor(()=>!$('edit-dialog').open,'edit form did not save')};
const checked=txt=>$('preview-status').dataset.kind===txt;
async function publish(version){
  press('publish');
  check($('confirm-dialog').open,'publish confirmation');
  press('accept-confirm');
  await waitFor(()=>$('version').textContent.endsWith(' '+version)&&$('publish').disabled,'publish version '+version);
}
let result;
try {
  await waitFor(()=>!$('add-source').disabled,'initial policy');
  check(document.documentElement.lang===expectedLanguage,'locale mismatch');
  const title=narrow?'数据权限策略':'Data access policies';
  check(document.querySelector('h1').textContent===title,'localized heading');
  check(document.documentElement.scrollWidth<=innerWidth,'initial horizontal overflow');
  check(!narrow||innerWidth===390,'narrow viewport was not applied: '+innerWidth);
  const unauthorized=await fetch('../api/doolla/v2/admin/policy',{credentials:'omit'});
  check(unauthorized.status===403,'user can read privileged policy');
  press('add-source');
  check(document.activeElement.name==='source_id','focus on source');
  set(form().elements.source_id,'mes');
  await submitEdit();
  press('add-table');
  set(form().elements.table_id,'orders');
  set(form().elements.bindings,'mssql=dbo.orders');
  set(form().elements.columns,'tenant,plant,quantity,cost');
  set(form().elements.tenant_column,'tenant');
  await submitEdit();
  await nav('grants');
  press('add-grant');
  set(form().elements.grant_id,'source');
  set(form().elements.tenant,'T1');
  set(form().elements.principal,'planner');
  await submitEdit();
  press('add-grant');
  set(form().elements.grant_id,'orders-read');
  set(form().elements.tenant,'T1');
  set(form().elements.principal,'planner');
  set(form().elements.table,'orders','change');
  const columnRow=name=>[...form().querySelectorAll('.field-rule')].find(r=>r.querySelector('label').firstChild.textContent===name);
  set(columnRow('quantity').querySelector('select'),'raw','change');
  set(columnRow('cost').querySelector('select'),'deny','change');
  for (const box of columnRow('cost').querySelectorAll('input')) box.checked=box.value==='filter';
  const addCondition=[...form().querySelectorAll('fieldset button')].find(b=>!b.classList.contains('danger'));
  addCondition.click();
  const conditionInputs=form().querySelectorAll('.condition .grid input');
  set(conditionInputs[0],'plant');set(conditionInputs[1],'plants');
  await submitEdit();
  const grantRow=[...$('grants-list').querySelectorAll('tbody tr')].find(r=>r.cells[0].textContent==='orders-read');
  grantRow.querySelector('button.link').click();
  check(!columnRow('cost').querySelector('fieldset').hidden,'selective field denial cannot be edited');
  check([...columnRow('cost').querySelectorAll('input:checked')].map(b=>b.value).join(',')==='filter','selective denial changed after edit');
  await submitEdit();
  await nav('preview');
  const p=$('preview-form');
  set(p.elements.subject,'employee');set(p.elements.tenant,'T1');set(p.elements.groups,'planner');
  set(p.elements.attributes,'plants=SZ');set(p.elements.uses,'quantity=aggregate');
  p.requestSubmit();
  await waitFor(()=>checked('ok') && !$('preview-output').hidden,'draft permit');
  check($('preview-output').textContent.includes('orders-read'),'matched rule not shown');
  set(p.elements.requested,'plant=SH');
  p.requestSubmit();
  await waitFor(()=>checked('error') && !$('preview-output').hidden,'draft scope denial');
  await publish(1);
  await nav('grants');
  const removeSource=[...document.querySelectorAll('#grants-list tbody tr')].find(r=>r.cells[0].textContent==='source').querySelector('button.danger');
  removeSource.click();press('accept-confirm');
  await waitFor(()=>!$('publish').disabled,'draft removal');
  await publish(2);
  await nav('preview');
  set(p.elements.requested,'');
  p.requestSubmit();await waitFor(()=>checked('error') && !$('preview-output').hidden,'revoked access');
  await nav('history');
  await waitFor(()=>$('history-list').querySelectorAll('tbody tr').length===2,'history');
  const old=[...$('history-list').querySelectorAll('tbody tr')].find(r=>r.cells[0].textContent==='1');
  old.querySelector('button').click();press('accept-confirm');
  await waitFor(()=>$('version').textContent.endsWith(' 3'),'rollback');
  await nav('preview');
  p.requestSubmit();await waitFor(()=>checked('ok') && !$('preview-output').hidden,'restored permissions');
  await nav('audit');
  await waitFor(()=>$('audit-list').querySelector('.empty'),'empty audit');
  await nav('history');
  press('restore-initial');press('accept-confirm');
  await waitFor(()=>$('version').textContent.endsWith(' 4'),'reset to initial policy');
  await waitFor(()=>[...$('history-list').querySelectorAll('tbody tr')].some(row=>row.cells[0].textContent==='4' && row.cells[3].textContent==='0'),'initial rollback source');
  await nav('preview');
  check($('try').disabled,'initial deny-all policy still has previewable tables');
  check(document.documentElement.scrollWidth<=innerWidth,'horizontal overflow after editing');
  result='passed';
} catch(e) { result=String(e)+' | '+location.href; }
await fetch('/report',{method:'POST',body:result});
`
