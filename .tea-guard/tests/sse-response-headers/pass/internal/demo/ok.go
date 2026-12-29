package demo

import (
	"net/http"

	"github.com/futuretea/tea-ai/internal/protocol"
)

func ok(w http.ResponseWriter) { protocol.WriteSSEHeaders(w, http.StatusOK) }
