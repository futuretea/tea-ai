package demo

import "net/http"

func bad1(w http.ResponseWriter) { w.Header().Add("Content-Type", "Text/Event-Stream") }
func bad2(w http.ResponseWriter) { w.Header()["Content-Type"] = []string{"text/event-stream"} }
