package handlers

import (
	"bytes"
	"html/template"
	"log/slog"
	"net/http"
)

// execute runs the named template and writes it to w, logging (rather than
// panicking) on failure since a broken template shouldn't take the whole
// request handler down uncontrolled.
func execute(w http.ResponseWriter, tmpl *template.Template, name string, data any) {
	executeStatus(w, http.StatusOK, tmpl, name, data)
}

func executeStatus(w http.ResponseWriter, status int, tmpl *template.Template, name string, data any) {
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		slog.Error("template render failed", "template", name, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	if status > 0 && status != http.StatusOK {
		w.WriteHeader(status)
	}
	_, _ = buf.WriteTo(w)
}
