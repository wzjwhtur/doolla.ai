package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"testing"
	"time"

	doolla "doolla.ai/sdk"
)

// A gateway exposes only the nested mount. An accidental root-relative
// request cannot reach the service or satisfy any of the assertions below.
func TestBrowserBehindPrefixStrippingProxy(t *testing.T) {
	chrome := os.Getenv("CHROME_BIN")
	if chrome == "" {
		t.Skip("set CHROME_BIN to run the browser integration test")
	}
	agent, err := doolla.NewAgent(&doolla.MockModel{Response: "Mounted answer"}, "")
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(doolla.NewServer(agent, nil))
	t.Cleanup(backend.Close)
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "/enterprise/doolla"
	gateway := http.NewServeMux()
	gateway.Handle(prefix+"/", http.StripPrefix(prefix, httputil.NewSingleHostReverseProxy(target)))
	report := make(chan string, 1)
	gateway.HandleFunc("POST /report", func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(io.LimitReader(r.Body, 2048))
		if err != nil {
			t.Error(err)
		}
		report <- string(data)
	})
	gateway.HandleFunc("GET /verify", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<!doctype html>
<iframe id="home" src="/enterprise/doolla/"></iframe>
<iframe id="docs" src="/enterprise/doolla/docs?locale=en"></iframe>
<script>
window.onload = async () => {
  let result;
  try {
    const home = document.querySelector('#home').contentWindow;
    const chat = home.document.querySelector('doolla-chat');
    if (!home.customElements.get('doolla-chat')) throw Error('embedded bundle did not load under prefix');
    await chat.updateComplete;
    let outcome;
    chat.addEventListener('turn-completed', e => outcome = e.detail.status);
    if (!await chat.sendMessage('hello') || outcome !== 'succeeded') throw Error('chat request failed');
    const api = chat.getApiClient();
    const poll = await api.sendPollMessage({message:'hello'});
    if (!poll.chunks.some(c => c.rich.data.content?.includes('Mounted answer'))) throw Error('poll answer missing');
    const ws = await api.createWebSocketConnection();
    try {
      const frames = await api.sendWebSocketMessage(ws, {message:'hello', conversation_id:'mounted'});
      let ok = false;
      for await (const frame of frames) if (frame.rich.data.content?.includes('Mounted answer')) ok = true;
      if (!ok) throw Error('websocket answer missing');
    } finally { ws.close(); }
    const docs = document.querySelector('#docs').contentDocument;
    const link = docs.querySelector('a[href*="openapi.json"]');
    const schema = await (await fetch(link.href)).json();
    if (!docs.querySelector('#operations details') || !schema.paths['/health'] ||
        new URL(schema.servers[0].url, link.href).pathname !== '/enterprise/doolla/') throw Error('schema mount lost');
    docs.querySelector('#try').requestSubmit();
    const output = docs.querySelector('#result');
    await new Promise(resolve => {
      if (!docs.querySelector('button').disabled) return resolve();
      const observer = new MutationObserver(() => {
        if (!docs.querySelector('button').disabled) { observer.disconnect(); resolve(); }
      });
      observer.observe(docs.querySelector('button'), {attributes:true});
    });
    if (!output.textContent.startsWith('200 ') || !output.textContent.includes('turn_outcome')) throw Error('docs try request failed');
    result = 'passed';
  } catch(e) { result = String(e); }
  await fetch('/report', {method:'POST', body:result});
};
</script>`)
	})
	host := httptest.NewServer(gateway)
	t.Cleanup(host.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	openTestBrowser(t, chrome, host.URL+"/verify")
	select {
	case got := <-report:
		if got != "passed" {
			t.Fatal(got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
