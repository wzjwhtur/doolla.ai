package tests

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"doolla.ai/sdk"
)

func TestChartTypesAndExactValues(t *testing.T) {
	for _, tc := range []struct {
		name, data, kind, trace, mode string
		want, reject                  string
	}{
		{"identifier grouping", "code,qty\n001,10\n1,20\nA,30\n001,5", "pie", "pie", "", `"labels":["001","1","A"],"type":"pie","values":[15,20,30]`, ""},
		{"decimal sums", "code,qty\nA,0.1\nA,0.2", "bar", "bar", "", `"y":[0.3]`, ""},
		{"requested line", "code,qty\nA,1\nB,2", "line", "scatter", "lines", `"y":[1,2]`, ""},
		{"requested scatter", "x,y\n1,2\n2,3", "scatter", "scatter", "markers", `"x":[1,2]`, ""},
		{"requested histogram", "value\n1\n2", "histogram", "histogram", "", `"x":[1,2]`, ""},
		{"explicit table", "value\n1.00", "table", "table", "", `"1.00"`, ""},
		{"unsafe integer", "code,qty\nA,9007199254740993", "", "table", "", `"9007199254740993"`, ""},
		{"unsafe decimal", "code,qty\nA,0.10000000000000001", "", "table", "", `"0.10000000000000001"`, ""},
		{"unsafe sum", "code,qty\nA,9007199254740991\nA,2", "", "table", "", `"9007199254740991","2"`, ""},
		{"precision warning", "code,qty\nA,9007199254740993", "bar", "", "", "", "precision"},
		{"negative slice", "code,qty\nA,-1", "pie", "", "", "", "incompatible"},
		{"empty pie", "code,qty\nA,0", "pie", "", "", "", "incompatible"},
		{"invalid scatter", "x,y\nA,B", "scatter", "", "", "", "incompatible"},
		{"unknown type", "x,y\nA,1", "map", "", "", "", "incompatible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := doolla.User{ID: "charts"}
			files := doolla.Artifacts{Directory: t.TempDir()}
			if err := files.Write(u, "chart.csv", []byte(tc.data)); err != nil {
				t.Fatal(err)
			}
			args, err := json.Marshal(map[string]string{"filename": "chart.csv", "chart_type": tc.kind})
			if err != nil {
				t.Fatal(err)
			}
			chart, err := (doolla.VisualizationTool{Artifacts: files}).Run(t.Context(), u, args)
			if tc.reject != "" {
				if err == nil || !strings.Contains(err.Error(), tc.reject) {
					t.Fatalf("expected %q, got %v", tc.reject, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			trace := chart.Component.Data["data"].([]map[string]any)[0]
			if trace["type"] != tc.trace || tc.mode != "" && trace["mode"] != tc.mode {
				t.Fatal(trace)
			}
			output, err := json.Marshal(trace)
			if err != nil || !strings.Contains(string(output), tc.want) {
				t.Fatalf("want %s in %s, err=%v", tc.want, output, err)
			}
		})
	}
}

// The schema column in a SQL summary can be constant or a second, independent
// dimension. Neither case turns the measure into a row count.
func TestBarChartColumns(t *testing.T) {
	const summary = "TABLE_SCHEMA,prefix,cnt\ndbo,Pro,52\ndbo,Base,38"
	const mixed = "TABLE_SCHEMA,prefix,cnt\ndbo,Pro,52\narchive,Base,38"
	for _, tc := range []struct{ name, csv, kind, x, y, trace, values, failure string }{
		{"infer auto", summary, "auto", "", "", "bar", `"y":[38,52]`, ""},
		{"infer requested bar", summary, "bar", "", "", "bar", `"y":[38,52]`, ""},
		{"ambiguous auto", mixed, "auto", "", "", "table", `"header":{"values":["TABLE_SCHEMA","prefix","cnt"]}`, ""},
		{"ambiguous bar", mixed, "bar", "", "", "", "", "x_column"},
		{"explicit columns", mixed, "bar", "prefix", "cnt", "bar", `"y":[38,52]`, ""},
		{"large numeric labels", "other,code,qty\nx,9007199254740993,8", "bar", "code", "qty", "bar", `"x":["9007199254740993"]`, ""},
		{"unknown", summary, "bar", "missing", "cnt", "", "", "TABLE_SCHEMA, prefix, cnt"},
		{"duplicate", "a,a,cnt\nx,y,5", "bar", "a", "cnt", "", "", "a, a, cnt"},
		{"missing y", summary, "bar", "prefix", "", "", "", "TABLE_SCHEMA, prefix, cnt"},
		{"same axis", summary, "bar", "cnt", "cnt", "", "", "TABLE_SCHEMA, prefix, cnt"},
		{"nonnumeric y", summary, "bar", "cnt", "prefix", "", "", "TABLE_SCHEMA, prefix, cnt"},
		{"wrong chart", summary, "line", "prefix", "cnt", "", "", "bar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := doolla.VisualizationTool{Artifacts: chartStreamFiles{content: tc.csv}}
			raw, err := json.Marshal(map[string]string{"filename": "summary.csv", "chart_type": tc.kind, "x_column": tc.x, "y_column": tc.y})
			if err != nil {
				t.Fatal(err)
			}
			result, err := tool.Run(t.Context(), doolla.User{ID: "charts"}, raw)
			if tc.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tc.failure) {
					t.Fatalf("want %q, got %v", tc.failure, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			traces := result.Component.Data["data"].([]map[string]any)
			data, err := json.Marshal(traces)
			if err != nil || len(traces) != 1 || traces[0]["type"] != tc.trace || !strings.Contains(string(data), tc.values) {
				t.Fatalf("unexpected traces %s (%v)", data, err)
			}
		})
	}
}

// A stream-capable adapter must not be asked to materialize the entire object.
type chartStreamFiles struct {
	doolla.ResultFiles
	content string
}

func (f chartStreamFiles) OpenResult(doolla.User, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(f.content)), nil
}

func TestChartCSVReadBudget(t *testing.T) {
	const capBytes = doolla.DefaultSQLMaxBytes
	const capRows = doolla.DefaultSQLMaxRows
	for _, tc := range []struct {
		name, body         string
		rows               int
		truncated, wantErr bool
	}{
		{"exact row cap", "label\n" + strings.Repeat("done\n", capRows), capRows, false, false},
		{"extra row", "label\n" + strings.Repeat("done\n", capRows+1), capRows, true, false},
		{"exact byte cap", "label\n" + strings.Repeat("a", capBytes-len("label\n")-1) + "\n", 1, false, false},
		{"partial quoted row discarded", "label\nkept\n\"" + strings.Repeat("z", capBytes) + "\nrest\"\n", 1, true, false},
		{"oversize first row", "label\n" + strings.Repeat("a", capBytes), 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := 0
			var last string
			tool := (doolla.VisualizationTool{Artifacts: chartStreamFiles{content: tc.body}}).WithGenerator(func(rows [][]string, _ string) (map[string]any, error) {
				count = len(rows) - 1
				last = rows[count][0]
				return map[string]any{"data": []any{}}, nil
			})
			result, err := tool.Run(t.Context(), doolla.User{ID: "u"}, []byte(`{"filename":"input.csv"}`))
			if tc.wantErr {
				if err == nil || count != 0 {
					t.Fatalf("rows=%d err=%v", count, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if count != tc.rows || (result.Component.Data["truncated"] == true) != tc.truncated || (result.Metadata["truncated"] == true) != tc.truncated {
				t.Fatalf("rows=%d truncated=%v", count, result.Metadata["truncated"])
			}
			if tc.name == "partial quoted row discarded" && last != "kept" {
				t.Fatalf("unexpected partial row %q", last)
			}
		})
	}
}

func TestChartTruncationAfterReopeningArtifact(t *testing.T) {
	u := doolla.User{ID: "chart-user"}
	files := doolla.Artifacts{Directory: t.TempDir()}
	runner := &scalarFixture{results: []doolla.SQLResult{{Columns: []string{"label"}, Rows: []map[string]any{{"label": "done"}, {"label": "queued"}}}}}
	query, err := (doolla.SQLTool{Runner: runner, Artifacts: files, Limits: doolla.SQLResultLimits{MaxRows: 1}}).Run(t.Context(), u, []byte(`{"sql":"SELECT label FROM jobs"}`))
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]any{"filename": query.Metadata["output_file"]})
	if err != nil {
		t.Fatal(err)
	}
	result, err := (doolla.VisualizationTool{Artifacts: doolla.Artifacts{Directory: files.Directory}}).Run(t.Context(), u, args)
	if err != nil {
		t.Fatal(err)
	}
	if result.Component.Data["truncated"] != true || !strings.Contains(result.Content, "total is unknown") {
		t.Fatalf("missing preview notice: %v", result)
	}
	trace := result.Component.Data["data"].([]map[string]any)[0]
	if !slices.Equal(trace["x"].([]string), []string{"done"}) {
		t.Fatal(trace)
	}
}

func TestChartCategoricalAxisPreservesPaddedIDs(t *testing.T) {
	for _, tc := range []struct{ name, data, kind string }{
		{"one categorical column", "code\n001\n1", "auto"},
		{"grouped categorical counts", "code,dept\n001,A\n1,A", "auto"},
		{"explicit line", "code,qty\n001,5\n1,7", "line"},
		{"explicit scatter", "code,qty\n001,5\n1,7", "scatter"},
		{"category totals", "code,qty\n001,5\n1,7", "bar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := doolla.User{ID: "viewer"}
			files := doolla.Artifacts{Directory: t.TempDir()}
			if err := files.Write(u, "input.csv", []byte(tc.data)); err != nil {
				t.Fatal(err)
			}
			args, err := json.Marshal(map[string]string{"filename": "input.csv", "chart_type": tc.kind})
			if err != nil {
				t.Fatal(err)
			}
			chart, err := (doolla.VisualizationTool{Artifacts: files}).Run(t.Context(), u, args)
			if err != nil {
				t.Fatal(err)
			}
			axis := chart.Component.Data["layout"].(map[string]any)["xaxis"].(map[string]any)
			trace := chart.Component.Data["data"].([]map[string]any)[0]
			x, err := json.Marshal(trace["x"])
			if err != nil || string(x) != `["001","1"]` || axis["type"] != "category" {
				t.Fatalf("axis=%v x=%s err=%v", axis, x, err)
			}
		})
	}
}

func TestPrecisionFallbackRetainsBothChartNotices(t *testing.T) {
	dir := doolla.Artifacts{Directory: t.TempDir()}
	user := doolla.User{ID: "viewer"}
	samples := "code,amount\n" + strings.Repeat("A,9007199254740993\n", doolla.DefaultSQLMaxRows+1)
	if err := dir.Write(user, "large.csv", []byte(samples)); err != nil {
		t.Fatal(err)
	}
	chart, err := (doolla.VisualizationTool{Artifacts: dir}).Run(t.Context(), user, []byte(`{"filename":"large.csv"}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{chart.Content, chart.Component.Data["description"].(string)} {
		if !strings.Contains(text, "preserve exact numeric values") || !strings.Contains(text, "total is unknown") {
			t.Fatal(text)
		}
	}
}

func TestChartPreviewNoticeInFinalAnswer(t *testing.T) {
	u := doolla.User{ID: "viewer"}
	files := doolla.Artifacts{Directory: t.TempDir()}
	runner := &scalarFixture{results: []doolla.SQLResult{{Columns: []string{"status"}, Rows: []map[string]any{{"status": "ready"}, {"status": "pending"}}}}}
	q, err := (doolla.SQLTool{Runner: runner, Limits: doolla.SQLResultLimits{MaxRows: 1}, Artifacts: files}).Run(t.Context(), u, []byte(`{"sql":"SELECT status FROM orders"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := files.Write(u, "complete.csv", []byte("status\nready\n")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, file, locale, answer, notice string
		redact                             bool
	}{
		{"previous SQL preview", q.Metadata["output_file"].(string), "zh-CN", "图已生成。", "图表使用了截断的预览数据", false},
		{"complete file", "complete.csv", "en", "Chart ready.", "", false},
		{"hook withheld receipt", q.Metadata["output_file"].(string), "en", "Chart ready.", "", true},
		{"model already included notice", q.Metadata["output_file"].(string), "en", "Chart ready. This chart uses a truncated preview. Its totals describe only the rows shown.", "This chart uses a truncated preview.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := json.Marshal(map[string]string{"filename": tc.file})
			if err != nil {
				t.Fatal(err)
			}
			model := &doolla.MockModel{Replies: []doolla.Message{{ToolCalls: []doolla.ToolCall{{ID: "chart", Function: doolla.FunctionCall{Name: "visualize_data", Arguments: string(args)}}}}, {Content: tc.answer}}}
			cfg := doolla.AgentConfig{DefaultLocale: tc.locale, VerifyToolAnswers: true, UIFeatures: map[string][]string{"intermediate_results": {"analyst"}}}
			if tc.redact {
				cfg.Hooks = []doolla.Hooks{{AfterToolResult: func(context.Context, doolla.Turn, doolla.ToolCall, doolla.ToolResult) (*doolla.ToolResult, error) {
					return &doolla.ToolResult{Content: "Completed"}, nil
				}}}
			}
			a, err := doolla.NewConfiguredAgent(model, cfg, doolla.Registration{Tool: doolla.VisualizationTool{Artifacts: files}})
			if err != nil {
				t.Fatal(err)
			}
			var answers []string
			err = a.Chat(t.Context(), u, "review", "Draw the saved chart", func(c doolla.Component) error {
				if c.Type == "chart" {
					t.Fatal("intermediate chart was published")
				}
				if c.Type == "text" {
					answers = append(answers, c.Data["content"].(string))
				}
				return nil
			})
			if err != nil || len(answers) != 1 {
				t.Fatalf("answers=%v err=%v", answers, err)
			}
			if tc.notice == "" {
				if answers[0] != tc.answer {
					t.Fatalf("unexpected notice: %s", answers[0])
				}
			} else if !strings.HasPrefix(answers[0], tc.answer) || strings.Count(answers[0], tc.notice) != 1 {
				t.Fatalf("missing or duplicate preview notice: %s", answers[0])
			}
		})
	}
}
