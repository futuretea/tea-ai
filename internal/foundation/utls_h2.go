package foundation

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http2"
)

const (
	h2HdrWaiting int32 = iota
	h2HdrOK
	h2HdrTimedOut
)

type cancelOnCloseBody struct {
	io.ReadCloser
	once   sync.Once
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.cancel)
	return err
}

func (rt *utlsRoundTripper) roundTripReusedH2(addr string, cc *http2.ClientConn, req *http.Request) (*http.Response, error) { //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	resp, err, timedOut := rt.roundTripH2(addr, cc, req)
	if err == nil || timedOut || !canRetryStaleH2(req, cc) {
		return resp, err
	}
	retryReq, rewindErr := cloneReplayableRequest(req)
	if rewindErr != nil {
		return nil, err
	}
	return rt.probeAndRoundTrip(addr, retryReq)
}

func (rt *utlsRoundTripper) roundTripH2(addr string, cc *http2.ClientConn, req *http.Request) (*http.Response, error, bool) { //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	if rt.responseHeaderTimeout <= 0 {
		resp, err := cc.RoundTrip(req)
		if err != nil {
			rt.evictIfClosingH2(addr, cc)
		}
		return resp, err, false
	}
	hdrCtx, cancelHdr := context.WithCancel(req.Context())
	var state atomic.Int32
	timer := time.AfterFunc(rt.responseHeaderTimeout, func() {
		if state.CompareAndSwap(h2HdrWaiting, h2HdrTimedOut) {
			cancelHdr()
		}
	})
	resp, err := cc.RoundTrip(req.Clone(hdrCtx))
	won := err == nil && state.CompareAndSwap(h2HdrWaiting, h2HdrOK)
	timer.Stop()
	if err != nil {
		cancelHdr()
		rt.evictIfClosingH2(addr, cc)
		if state.Load() == h2HdrTimedOut {
			return nil, context.DeadlineExceeded, true
		}
		return nil, err, false
	}
	if !won {
		_ = resp.Body.Close()
		cancelHdr()
		return nil, context.DeadlineExceeded, true
	}
	resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancelHdr}
	return resp, nil, false
}

func canRetryStaleH2(req *http.Request, cc *http2.ClientConn) bool { //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	if req.Context().Err() != nil || cc.CanTakeNewRequest() {
		return false
	}
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

func cloneReplayableRequest(req *http.Request) (*http.Request, error) {
	clone := req.Clone(req.Context())
	if req.Body != nil && req.Body != http.NoBody {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		clone.Body = body
	}
	return clone, nil
}

func (rt *utlsRoundTripper) getHealthyH2(addr string) *http2.ClientConn { //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	rt.mu.Lock()
	list := rt.h2Conns[addr]
	var kept, toRetire []*http2.ClientConn //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	var chosen *http2.ClientConn           //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	for _, cc := range list {
		if chosen == nil && cc.CanTakeNewRequest() {
			chosen = cc
			kept = append(kept, cc)
			continue
		}
		st := cc.State()
		if st.Closed || st.Closing {
			toRetire = append(toRetire, cc)
			continue
		}
		kept = append(kept, cc)
	}
	if len(kept) == 0 {
		delete(rt.h2Conns, addr)
	} else {
		rt.h2Conns[addr] = kept
	}
	rt.mu.Unlock()
	retireH2Conns(toRetire)
	return chosen
}

func (rt *utlsRoundTripper) storeOrReuseH2(addr string, fresh *http2.ClientConn) *http2.ClientConn { //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	rt.mu.Lock()
	var kept, toRetire []*http2.ClientConn //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	var reusable *http2.ClientConn         //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	for _, cc := range rt.h2Conns[addr] {
		if reusable == nil && cc.CanTakeNewRequest() {
			reusable = cc
			kept = append(kept, cc)
			continue
		}
		st := cc.State()
		if st.Closed || st.Closing {
			toRetire = append(toRetire, cc)
			continue
		}
		kept = append(kept, cc)
	}
	if reusable != nil {
		rt.h2Conns[addr] = kept
		rt.mu.Unlock()
		retireH2Conns(toRetire)
		retireH2Conn(fresh)
		return reusable
	}
	rt.h2Conns[addr] = append(kept, fresh)
	delete(rt.protoHint, addr)
	rt.mu.Unlock()
	retireH2Conns(toRetire)
	return fresh
}

func (rt *utlsRoundTripper) evictIfClosingH2(addr string, target *http2.ClientConn) { //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	st := target.State()
	if !st.Closed && !st.Closing {
		return
	}
	rt.mu.Lock()
	list := rt.h2Conns[addr]
	var kept []*http2.ClientConn //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	found := false
	for _, cc := range list {
		if cc == target {
			found = true
			continue
		}
		kept = append(kept, cc)
	}
	if len(kept) == 0 {
		delete(rt.h2Conns, addr)
	} else {
		rt.h2Conns[addr] = kept
	}
	rt.mu.Unlock()
	if found {
		retireH2Conn(target)
	}
}

func retireH2Conns(conns []*http2.ClientConn) { //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	for _, cc := range conns {
		retireH2Conn(cc)
	}
}

func retireH2Conn(cc *http2.ClientConn) { //nolint:staticcheck // Required for *utls.UConn HTTP/2 on Go 1.26.
	if cc == nil {
		return
	}
	cc.SetDoNotReuse()
	st := cc.State()
	if st.Closed {
		return
	}
	if st.StreamsActive == 0 && st.StreamsReserved == 0 && st.StreamsPending == 0 {
		_ = cc.Close()
		return
	}
	go func() { _ = cc.Shutdown(context.Background()) }()
}
