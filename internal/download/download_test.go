package download

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBrowserHeaders(t *testing.T) {
	var got http.Header
	handler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header })
	for scheme, srv := range map[string]*httptest.Server{
		"http":  httptest.NewServer(handler),
		"https": httptest.NewTLSServer(handler),
	} {
		defer srv.Close()
		own := map[string]string{"User-Agent": "own", "sec-ch-ua-mobile": "own"}
		if _, err := (Request{URL: srv.URL, Header: own, custcli: srv.Client()}).Bytes(); err != nil {
			t.Fatal(err)
		}
		if sent := got.Get("sec-ch-ua") != ""; sent != (scheme == "https") {
			t.Errorf("%s: sec-ch-ua sent: %v", scheme, sent)
		}
		for k := range own {
			if v := got.Values(k); len(v) != 1 || v[0] != "own" {
				t.Errorf("%s: %s = %q, want only the caller's", scheme, k, v)
			}
		}
	}
}
