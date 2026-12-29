package demo

import "net/http"

func ok(r *http.Request) string { return r.RemoteAddr }
