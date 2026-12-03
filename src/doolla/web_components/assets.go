// Package webui serves the repository's compiled web component from the Go binary.
package webui

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"html/template"
	"io"
	"net/http"
	"strings"

	"doolla.ai/sdk/internal/i18n"
)

//go:generate npm ci --no-audit --no-fund
//go:generate npm run build
//go:embed doolla-components.js.gz
var bundle []byte

//go:embed api.html
var apiDocs []byte

//go:embed openapi.json
var apiSchema []byte

var docsTemplate = template.Must(template.New("docs").Funcs(template.FuncMap{"t": i18n.Format}).Parse(string(apiDocs)))

// OpenAPI remains valid and readable as English JSON on disk. Its public labels
// use the same catalog as the API browser and are localized on request.
var schemaTranslations = func() map[string]string {
	const prefix = "server.docs."
	byEnglish := map[string]string{}
	for key, message := range i18n.MessagesWithPrefix(i18n.English, prefix) {
		byEnglish[message] = prefix + key
	}
	return byEnglish
}()

func ServeDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = docsTemplate.Execute(w, i18n.Resolve(i18n.Requested(r.Context()), "", ""))
}

func ServeSchema(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	locale := i18n.Requested(r.Context())
	if locale != i18n.Chinese {
		_, _ = w.Write(apiSchema)
		return
	}
	var schema map[string]any
	if err := json.Unmarshal(apiSchema, &schema); err != nil {
		http.Error(w, i18n.Format(locale, "server.error.request_incomplete"), http.StatusInternalServerError)
		return
	}
	localizeSchema(schema, locale)
	_ = json.NewEncoder(w).Encode(schema)
}

func localizeSchema(node map[string]any, locale string) {
	for field, value := range node {
		switch entry := value.(type) {
		case map[string]any:
			localizeSchema(entry, locale)
		case []any:
			for _, item := range entry {
				if child, ok := item.(map[string]any); ok {
					localizeSchema(child, locale)
				}
			}
		case string:
			if key := schemaTranslations[entry]; key != "" && (field == "title" || field == "summary" || field == "description") {
				node[field] = i18n.Format(locale, key)
			}
		}
	}
}

func Serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Vary", "Accept-Encoding")
	for _, entry := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		if strings.TrimSpace(entry) == "gzip" {
			w.Header().Set("Content-Encoding", "gzip")
			w.Write(bundle)
			return
		}
	}
	reader, err := gzip.NewReader(bytes.NewReader(bundle))
	if err != nil {
		http.Error(w, "invalid embedded frontend", 500)
		return
	}
	defer reader.Close()
	_, _ = io.Copy(w, reader)
}
