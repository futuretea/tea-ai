package sample

import "github.com/futuretea/tea-ai/internal/store"

func ok() (*store.Store, error) { return store.Open("x.db") }
