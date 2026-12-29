package ir

import (
	"encoding/json"
	"strings"
)

func ok(s string) bool { return json.Valid([]byte(strings.TrimSpace(s))) }
