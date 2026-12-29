package demo

import (
	"net/http"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
)

func ok() *http.Client { return foundation.DefaultOutboundHTTPClient(time.Second) }
