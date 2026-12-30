// Package web holds the one page people can use to try the service.
package web

import (
	_ "embed"
	"net/http"
)

//go:embed index.html
var page []byte

func Page(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(page)
}
