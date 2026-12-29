package demo

import "net/http"

func bad1(r *http.Request) []string { return r.Header["X-Forwarded-For"] }
func bad2(r *http.Request) string   { h := r.Header; return h.Get(`X-Forwarded-For`) }
