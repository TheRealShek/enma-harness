package eval

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestOpenCodeProxyOnlyForwardsSelectedModel(t *testing.T) {
	hits := 0

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++

		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("unexpected authorization at model server")
		}

		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	endpoint, err := url.Parse(upstream.URL + "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}

	proxy := modelProxy(endpoint, "fixed-model")

	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/api/pull", `{"model":"fixed-model"}`, http.StatusNotFound},
		{"/v1/chat/completions", `{"model":"other"}`, http.StatusBadRequest},
		{"/v1/chat/completions", `{"model":"fixed-model"}`, http.StatusNoContent},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer test")

		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)

		if rec.Code != tc.status {
			t.Errorf("%s: status = %d, want %d", tc.path, rec.Code, tc.status)
		}
	}

	if hits != 1 {
		t.Errorf("upstream requests = %d, want 1", hits)
	}
}
