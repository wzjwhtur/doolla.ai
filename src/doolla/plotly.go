package doolla

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"math/big"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"doolla.ai/sdk/internal/i18n"
)

type VisualizationTool struct{ Artifacts ResultFiles }

// WithGenerator supplies an application-defined Plotly figure generator.
// The rows include the CSV header. A nil generator selects PlotlyFigure.
func (t VisualizationTool) WithGenerator(generate func([][]string, string) (map[string]any, error)) Tool {
	if generate == nil {
		return t
	}
	spec := t.Spec()
	// Legacy generators select their own traces and take only rows and a title.
	for _, name := range []string{"chart_type", "x_column", "y_column"} {
		delete(spec.Parameters["properties"].(map[string]any), name)
	}
	return functionTool{spec, func(ctx context.Context, u User, raw json.RawMessage) (ToolResult, error) {
		return t.run(ctx, u, raw, generate)
	}}
}

func (t VisualizationTool) Spec() ToolSpec {
	return ToolSpec{"visualize_data", "Create a Plotly chart from a query result. Omit the source when this turn has one result; select its result_id when there are multiple results.",
		objectSchema(map[string]any{
			"result_id":  strField("Query result ID returned by run_sql in this turn, e.g. result_2"),
			"filename":   strField("Exact existing CSV filename, for charting a file directly"),
			"title":      strField("Chart title"),
			"x_column":   strField("Bar chart category. Use the exact CSV header and provide y_column; reuse the current query result."),
			"y_column":   strField("Bar chart numeric measure. Use the exact CSV header and provide x_column."),
			"chart_type": map[string]any{"type": "string", "enum": []string{"auto", "bar", "pie", "line", "scatter", "histogram", "table"}, "description": "Use the chart type requested by the user; otherwise use auto."},
		})}
}

func (t VisualizationTool) Run(ctx context.Context, u User, raw json.RawMessage) (ToolResult, error) {
	return t.run(ctx, u, raw, nil)
}

type visualizationArgs struct {
	ResultID  string `json:"result_id"`
	Filename  string `json:"filename"`
	Title     string `json:"title"`
	ChartType string `json:"chart_type"`
	XColumn   string `json:"x_column"`
	YColumn   string `json:"y_column"`
}

func (args visualizationArgs) source(ctx context.Context, results []queryResultArtifact) (string, error) {
	if args.ResultID != "" {
		if args.Filename != "" {
			return "", errors.New(i18n.T(ctx, "server.chart.exclusive"))
		}
		for _, result := range results {
			if result.id == args.ResultID {
				return result.filename, nil
			}
		}
		return "", errors.New(i18n.T(ctx, "server.chart.unknown_id", strconv.Quote(args.ResultID)) + queryResultChoices(ctx, results))
	}
	if args.Filename != "" {
		return args.Filename, nil
	}
	switch len(results) {
	case 0:
		return "", errors.New(i18n.T(ctx, "server.chart.no_result"))
	case 1:
		return results[0].filename, nil
	default:
		return "", errors.New(i18n.T(ctx, "server.chart.multiple") + queryResultChoices(ctx, results))
	}
}

func queryResultChoices(ctx context.Context, results []queryResultArtifact) string {
	if len(results) == 0 {
		return ""
	}
	ids := make([]string, len(results))
	for i, result := range results {
		ids[i] = result.id
	}
	return i18n.T(ctx, "server.chart.choices", strings.Join(ids, ", "))
}

func (t VisualizationTool) run(ctx context.Context, u User, raw json.RawMessage, generate func([][]string, string) (map[string]any, error)) (ToolResult, error) {
	var args visualizationArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return ToolResult{}, err
	}
	results, _ := ctx.Value(queryResultsKey{}).([]queryResultArtifact)
	filename, err := args.source(ctx, results)
	if err != nil {
		return ToolResult{}, err
	}
	if t.Artifacts == nil {
		t.Artifacts = Artifacts{Directory: "."}
	}
	rows, truncated, err := readChartCSV(ctx, t.Artifacts, u, filename)
	if err != nil {
		if args.Filename != "" && len(results) != 0 && errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("%w.%s", err, queryResultChoices(ctx, results))
		}
		return ToolResult{}, err
	}
	if args.Title == "" {
		args.Title = i18n.T(ctx, "server.chart.default_title", filename)
	}
	if len(rows) < 2 || len(rows[0]) == 0 {
		return ToolResult{}, errors.New(i18n.T(ctx, "server.chart.empty"))
	}
	var chart map[string]any
	var precisionFallback bool
	if generate == nil {
		chart, precisionFallback, err = plotlyFigure(ctx, rows, args)
	} else if (args.ChartType == "" || args.ChartType == "auto") && args.XColumn == "" && args.YColumn == "" {
		chart, err = generate(rows, args.Title)
	} else {
		return ToolResult{}, errors.New(i18n.T(ctx, "server.chart.custom_type"))
	}
	if err != nil {
		return ToolResult{}, err
	}
	if chart == nil {
		return ToolResult{}, errors.New(i18n.T(ctx, "server.chart.empty_figure"))
	}
	dataFields := maps.Clone(chart)
	dataFields["chart_type"] = "plotly"
	dataFields["title"] = args.Title
	dataFields["config"] = map[string]any{"data_shape": map[string]int{"rows": len(rows) - 1, "columns": len(rows[0])}, "source_file": filename}
	summary := i18n.T(ctx, "server.chart.created", len(rows)-1, filename)
	metadata := map[string]any{"filename": filename, "rows": len(rows) - 1, "columns": len(rows[0]), "chart": chart}
	// SQLTool has always named partial exports with this reserved prefix.
	// Consult both the durable filename and any in-turn result receipt.
	truncated = truncated || sqlPreviewName.MatchString(path.Base(filename))
	for _, result := range results {
		if result.filename == filename && result.truncated {
			truncated = true
		}
	}
	var notices []string
	if precisionFallback {
		notices = append(notices, i18n.T(ctx, "server.chart.precision_table"))
	}
	if truncated {
		notices = append(notices, i18n.T(ctx, "server.query.limited", len(rows)-1))
		dataFields["truncated"], metadata["truncated"] = true, true
	}
	if len(notices) > 0 {
		description := strings.Join(notices, "\n")
		dataFields["description"] = description
		summary += "\n" + description
	}
	return ToolResult{Content: summary, Component: &Component{Type: "chart", Data: dataFields, Simple: plainToolText(summary)}, Metadata: metadata}, nil
}

// Bound both CSV input bytes and retained records; an incomplete final record is
// never passed to a chart generator. The extra byte distinguishes exact fits.
func readChartCSV(ctx context.Context, files ResultFiles, u User, filename string) ([][]string, bool, error) {
	var source io.Reader
	if f, ok := files.(interface {
		OpenResult(User, string) (io.ReadCloser, error)
	}); ok {
		r, err := f.OpenResult(u, filename)
		if err != nil {
			return nil, false, err
		}
		defer r.Close()
		source = r
	} else {
		// Existing SDK stores implement Read; they own their fetch/allocation.
		b, err := files.Read(u, filename)
		if err != nil {
			return nil, false, err
		}
		source = bytes.NewReader(b)
	}
	limited := &io.LimitedReader{R: source, N: DefaultSQLMaxBytes + 1}
	r := csv.NewReader(limited)
	var rows [][]string
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		record, err := r.Read()
		if r.InputOffset() > DefaultSQLMaxBytes {
			if len(rows) < 2 {
				return nil, false, errors.New(i18n.T(ctx, "server.chart.row_too_large"))
			}
			return rows, true, nil
		}
		if err == io.EOF {
			return rows, false, nil
		}
		if len(rows) == DefaultSQLMaxRows+1 {
			return rows, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		rows = append(rows, record)
	}
}

// PlotlyFigure creates the same chart families as the Python chart generator.
// Input includes a CSV header in the first row.
func PlotlyFigure(rows [][]string, title string) (map[string]any, error) {
	figure, _, err := plotlyFigure(context.Background(), rows, visualizationArgs{Title: title})
	return figure, err
}

func plotlyFigure(ctx context.Context, rows [][]string, args visualizationArgs) (map[string]any, bool, error) {
	if len(rows) < 2 || len(rows[0]) == 0 {
		return nil, false, errors.New("cannot visualize an empty data set")
	}
	kind := args.ChartType
	headers := rows[0]
	selected := args.XColumn != "" || args.YColumn != ""
	if selected {
		if kind != "" && kind != "bar" && kind != "auto" {
			return nil, false, errors.New(i18n.T(ctx, "server.chart.axes_kind"))
		}
		x, y := slices.Index(headers, args.XColumn), slices.Index(headers, args.YColumn)
		if args.XColumn == "" || args.YColumn == "" || x < 0 || y < 0 || x == y ||
			slices.Contains(headers[x+1:], args.XColumn) || slices.Contains(headers[y+1:], args.YColumn) {
			return nil, false, errors.New(i18n.T(ctx, "server.chart.axes_names", strings.Join(headers, ", ")))
		}
		projected := make([][]string, len(rows))
		for i, row := range rows {
			if len(row) != len(headers) {
				return nil, false, errors.New("inconsistent column count")
			}
			projected[i] = []string{row[x], row[y]}
		}
		rows, kind = projected, "bar"
	}
	names := rows[0]
	cols := make([][]any, len(names))
	nums := make([][]float64, len(names))
	var numeric, category, dates []int
	unsafeNumeric := false
	for i := range names {
		isNum, isDate, precise := true, true, true
		nonempty := 0
		for _, row := range rows[1:] {
			if len(row) != len(names) {
				return nil, false, errors.New("inconsistent column count")
			}
			value := row[i]
			if value == "" {
				cols[i] = append(cols[i], nil)
				nums[i] = append(nums[i], math.NaN())
				continue
			}
			nonempty++
			// Keep CSV spelling until the entire column has been classified.
			cols[i] = append(cols[i], value)
			n, numericValue, exact := chartNumber(value)
			isNum, precise = isNum && numericValue, precise && exact
			nums[i] = append(nums[i], n)
			if _, err := time.Parse("2006-01-02", value); err != nil {
				if _, err := time.Parse(time.RFC3339, value); err != nil {
					isDate = false
				}
			}
		}
		switch {
		case selected && i == 0:
			// Explicit labels retain their original spelling, even for numeric IDs.
			category = append(category, i)
		case selected && (!isNum || nonempty == 0):
			return nil, false, errors.New(i18n.T(ctx, "server.chart.axes_measure", args.YColumn, strings.Join(headers, ", ")))
		case isNum && nonempty > 0:
			numeric = append(numeric, i)
			unsafeNumeric = unsafeNumeric || !precise
			if precise && kind != "table" {
				for j, n := range nums[i] {
					if !math.IsNaN(n) {
						cols[i][j] = n
					}
				}
			}
		case isDate && nonempty > 0:
			dates = append(dates, i)
		default:
			category = append(category, i)
		}
	}
	layout := map[string]any{"title": map[string]string{"text": args.Title}, "autosize": true, "font": map[string]string{"color": "#023d60"}, "colorway": []string{"#15a8a8", "#fe5d26", "#bf1363", "#023d60"}}
	axes := func(x, y string) {
		layout["xaxis"] = map[string]any{"title": map[string]string{"text": x}}
		layout["yaxis"] = map[string]any{"title": map[string]string{"text": y}}
	}
	traces := []map[string]any{}
	auto := kind == "" || kind == "auto"
	shapeError := func() error { return errors.New(i18n.T(ctx, "server.chart.shape", kind)) }
	table := func(fallback bool) (map[string]any, bool, error) {
		// Rebuild using original lexemes to retain all precision, scale and labels.
		values := cols
		if fallback || kind == "table" {
			values = make([][]any, len(names))
			for _, r := range rows[1:] {
				for i, v := range r {
					values[i] = append(values[i], v)
				}
			}
		}
		return map[string]any{"layout": layout, "data": []map[string]any{{"type": "table", "header": map[string]any{"values": names}, "cells": map[string]any{"values": values}}}}, fallback, nil
	}
	// In a grouped SQL result, constant descriptors add context but cannot
	// distinguish categories. Only infer an axis when exactly one varies.
	inferredLabel := -1
	measuredCategories := len(dates) == 0 && len(numeric) == 1 && len(category) >= 2
	if measuredCategories && (auto || kind == "bar") {
		for _, column := range category {
			if slices.IndexFunc(rows[2:], func(row []string) bool { return row[column] != rows[1][column] }) < 0 {
				continue
			}
			if inferredLabel >= 0 {
				inferredLabel = -1
				break
			}
			inferredLabel = column
		}
	}
	if kind == "table" || auto && (unsafeNumeric || inferredLabel < 0 && (len(names) >= 4 || measuredCategories)) {
		return table(auto && unsafeNumeric)
	}
	if unsafeNumeric {
		return nil, false, errors.New(i18n.T(ctx, "server.chart.precision"))
	}
	switch {
	case kind == "line" || kind == "scatter":
		if len(names) != 2 || !slices.Contains(numeric, 1) {
			return nil, false, shapeError()
		}
		axes(names[0], names[1])
		if slices.Contains(category, 0) {
			layout["xaxis"].(map[string]any)["type"] = "category"
		}
		mode := "markers"
		if kind == "line" {
			mode = "lines"
		}
		traces = append(traces, map[string]any{"type": "scatter", "mode": mode, "x": cols[0], "y": cols[1]})
	case kind == "histogram":
		if len(names) != 1 || len(numeric) != 1 {
			return nil, false, shapeError()
		}
		axes(names[0], i18n.T(ctx, "server.chart.count"))
		traces = append(traces, map[string]any{"type": "histogram", "x": cols[0]})
	case kind == "pie" || kind == "bar" || auto && len(dates) == 0 && len(numeric) == 1 && (len(category) == 1 || inferredLabel >= 0):
		label, measure := 0, -1
		switch {
		case inferredLabel >= 0:
			label, measure = inferredLabel, numeric[0]
		case len(names) == 1 && len(category) == 1: // count occurrences
		case len(names) == 2 && len(numeric) > 0:
			measure = numeric[len(numeric)-1]
			label = 1 - measure
		case kind == "bar":
			return nil, false, errors.New(i18n.T(ctx, "server.chart.axes_names", strings.Join(headers, ", ")))
		default:
			return nil, false, shapeError()
		}
		keys, values, err := categoryTotals(ctx, rows[1:], label, measure, kind)
		if errors.Is(err, errChartPrecision) {
			if auto {
				return table(true)
			}
			return nil, false, errors.New(i18n.T(ctx, "server.chart.precision"))
		}
		if err != nil {
			return nil, false, err
		}
		if kind == "pie" {
			traces = append(traces, map[string]any{"type": "pie", "labels": keys, "values": values})
		} else {
			yTitle := i18n.T(ctx, "server.chart.count")
			if measure >= 0 {
				yTitle = names[measure]
			}
			axes(names[label], yTitle)
			layout["xaxis"].(map[string]any)["type"] = "category"
			traces = append(traces, map[string]any{"type": "bar", "x": keys, "y": values})
		}
	case !auto:
		return nil, false, shapeError()
	case len(dates) > 0 && len(numeric) > 0:
		axes(names[dates[0]], i18n.T(ctx, "server.chart.value"))
		layout["hovermode"] = "x unified"
		for _, n := range numeric {
			traces = append(traces, map[string]any{"type": "scatter", "mode": "lines", "name": names[n], "x": cols[dates[0]], "y": cols[n]})
		}
	case len(numeric) == 1 && len(category) == 0:
		axes(names[numeric[0]], i18n.T(ctx, "server.chart.count"))
		layout["showlegend"] = false
		traces = append(traces, map[string]any{"type": "histogram", "x": cols[numeric[0]]})
	case len(numeric) == 2:
		axes(names[numeric[0]], names[numeric[1]])
		traces = append(traces, map[string]any{"type": "scatter", "mode": "markers", "x": cols[numeric[0]], "y": cols[numeric[1]]})
	case len(numeric) >= 3:
		z := make([][]any, len(numeric))
		for i, a := range numeric {
			for _, b := range numeric {
				z[i] = append(z[i], correlation(nums[a], nums[b]))
			}
		}
		traces = append(traces, map[string]any{"type": "heatmap", "x": names, "y": names, "z": z, "zmin": -1, "zmax": 1})
	case len(category) >= 2 && len(category) == len(names):
		layout["xaxis"] = map[string]any{"type": "category"}
		layout["barmode"] = "group"
		groups := map[string]map[string]int{}
		for i, v := range cols[category[1]] {
			if v == nil || cols[category[0]][i] == nil {
				continue
			}
			name := fmt.Sprint(v)
			if groups[name] == nil {
				groups[name] = map[string]int{}
			}
			groups[name][fmt.Sprint(cols[category[0]][i])]++
		}
		keys := make([]string, 0, len(groups))
		for k := range groups {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			xs := make([]string, 0, len(groups[k]))
			for x := range groups[k] {
				xs = append(xs, x)
			}
			sort.Strings(xs)
			ys := make([]int, len(xs))
			for i, x := range xs {
				ys[i] = groups[k][x]
			}
			traces = append(traces, map[string]any{"type": "bar", "name": k, "x": xs, "y": ys})
		}
	case len(category) >= 2:
		return table(false)
	case len(names) >= 2:
		traces = append(traces, map[string]any{"type": "bar", "x": cols[0], "y": cols[1]})
	case len(names) == 1 && len(category) == 1:
		counts := map[string]int{}
		for _, value := range cols[category[0]] {
			if value != nil {
				counts[fmt.Sprint(value)]++
			}
		}
		if len(counts) == 0 {
			return nil, false, errors.New(i18n.T(ctx, "server.chart.empty"))
		}
		keys := slices.Sorted(maps.Keys(counts))
		values := make([]int, len(keys))
		for i, k := range keys {
			values[i] = counts[k]
		}
		axes(names[category[0]], i18n.T(ctx, "server.chart.count"))
		layout["xaxis"].(map[string]any)["type"] = "category"
		traces = append(traces, map[string]any{"type": "bar", "x": keys, "y": values})
	default:
		return nil, false, errors.New("no suitable chart for these columns")
	}
	return map[string]any{"data": traces, "layout": layout}, false, nil
}

var errChartPrecision = errors.New("chart number loses precision")

func categoryTotals(ctx context.Context, rows [][]string, label, measure int, kind string) ([]string, []float64, error) {
	// Sum decimal source values exactly before converting the final series
	// for Plotly. A rounded or non-finite sum would misstate the SQL data.
	totals := map[string]*big.Rat{}
	for _, r := range rows {
		key := r[label]
		if key == "" {
			continue
		}
		amount := new(big.Rat).SetInt64(1)
		if measure >= 0 {
			amount.SetInt64(0)
			if r[measure] != "" {
				n, _, _ := chartNumber(r[measure])
				if n != 0 {
					amount.SetString(r[measure])
				}
			}
		}
		if kind == "pie" && amount.Sign() < 0 {
			return nil, nil, errors.New(i18n.T(ctx, "server.chart.shape", kind))
		}
		if totals[key] == nil {
			totals[key] = new(big.Rat)
		}
		totals[key].Add(totals[key], amount)
	}
	keys := slices.Sorted(maps.Keys(totals))
	if len(keys) == 0 {
		return nil, nil, errors.New(i18n.T(ctx, "server.chart.empty"))
	}
	values := make([]float64, len(keys))
	positive := false
	for i, k := range keys {
		n, _ := totals[k].Float64()
		if !representableDecimal(totals[k], n) {
			return nil, nil, errChartPrecision
		}
		values[i] = n
		positive = positive || n > 0
	}
	if kind == "pie" && !positive {
		return nil, nil, errors.New(i18n.T(ctx, "server.chart.shape", kind))
	}
	return keys, values, nil
}

// Match only SQLTool's generated preview names, including files from older releases.
var sqlPreviewName = regexp.MustCompile("^" + sqlPreviewPrefix + `[A-Z2-7]{26,}\.csv$`)

// chartNumber treats padded identifiers as labels and rejects conversions
// that cannot round-trip through the browser's decimal rendering.
var chartDecimal = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)

func chartNumber(value string) (n float64, numeric, exact bool) {
	if !chartDecimal.MatchString(value) {
		return 0, false, true
	}
	s := strings.TrimLeft(value, "+-")
	if len(s) > 1 && s[0] == '0' && s[1] >= '0' && s[1] <= '9' {
		return 0, false, true
	}
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsInf(n, 0) || len(value) > 128 {
		return n, true, false
	}
	if n == 0 {
		mantissa, _, _ := strings.Cut(strings.ToLower(value), "e")
		return n, true, !strings.ContainsAny(mantissa, "123456789")
	}
	if math.Trunc(n) == n && math.Abs(n) > 1<<53-1 {
		return n, true, false
	}
	if value == strconv.FormatFloat(n, 'g', -1, 64) {
		return n, true, true
	}
	r, ok := new(big.Rat).SetString(value)
	return n, true, ok && representableDecimal(r, n)
}

func representableDecimal(r *big.Rat, n float64) bool {
	if math.IsInf(n, 0) || math.IsNaN(n) || math.Trunc(n) == n && math.Abs(n) > 1<<53-1 {
		return false
	}
	rendered, ok := new(big.Rat).SetString(strconv.FormatFloat(n, 'g', -1, 64))
	return ok && rendered.Cmp(r) == 0
}
func correlation(a, b []float64) any {
	var sumA, sumB float64
	var n int
	for i := range a {
		if math.IsNaN(a[i]) || math.IsNaN(b[i]) {
			continue
		}
		sumA += a[i]
		sumB += b[i]
		n++
	}
	if n < 2 {
		return nil
	}
	avgA, avgB := sumA/float64(n), sumB/float64(n)
	var x, y, z float64
	for i := range a {
		if math.IsNaN(a[i]) || math.IsNaN(b[i]) {
			continue
		}
		da, db := a[i]-avgA, b[i]-avgB
		x += da * db
		y += da * da
		z += db * db
	}
	if y*z == 0 {
		return nil
	}
	return x / math.Sqrt(y*z)
}
