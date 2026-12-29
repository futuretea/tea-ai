package demo

import "net/http"

func bad1() http.Client  { return http.Client{} }
func bad2() *http.Client { return new(http.Client) }
