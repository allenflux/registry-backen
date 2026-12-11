package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestSelfhostedAdminSession(t *testing.T) {
	t.Parallel()

	key := strings.Repeat("ab", 32)
	password := strings.Repeat("é", 36)
	t.Run("access key", func(t *testing.T) {
		testSelfhostedAdminSession(t, key, "", key)
	})
	t.Run("password", func(t *testing.T) {
		testSelfhostedAdminSession(t, "", password, password)
	})
}

func testSelfhostedAdminSession(t *testing.T, key, password, credential string) {
	t.Helper()

	const origin = "https://registry.example.test"
	base, err := url.Parse(origin + ":443/artifacts")
	if err != nil {
		t.Fatal(err)
	}
	router, err := NewSelfhostedAdminHandler(key, password, "", base, nil)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, requestOrigin, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if requestOrigin != "" {
			req.Header.Set("Origin", requestOrigin)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("response missing no-store: %s %s", method, path)
		}
		return rec
	}
	status := func(cookie *http.Cookie) adminSessionStatus {
		t.Helper()
		res := request(http.MethodGet, SelfhostedAdminPath+"/session", "", "", cookie)
		var state adminSessionStatus
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &state) != nil {
			t.Fatalf("invalid session status: %d %s", res.Code, res.Body.String())
		}
		return state
	}

	if state := status(nil); state.Authenticated || !state.Enabled {
		t.Fatalf("unexpected initial session state: %+v", state)
	}
	if res := request(http.MethodDelete, SelfhostedAdminPath+"/nodes/demo", origin, "", nil); res.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous deletion: %d", res.Code)
	}
	body := `{"accessKey":"` + credential + `"}`
	if res := request(http.MethodPost, SelfhostedAdminPath+"/session", "https://foreign.example.test", body, nil); res.Code != http.StatusForbidden {
		t.Fatalf("cross-origin login: %d", res.Code)
	}
	if res := request(http.MethodPost, SelfhostedAdminPath+"/session", origin, `{"accessKey":"wrong"}`, nil); res.Code != http.StatusUnauthorized {
		t.Fatalf("invalid login: %d", res.Code)
	}
	res := request(http.MethodPost, SelfhostedAdminPath+"/session", origin, body, nil)
	if res.Code != http.StatusOK {
		t.Fatalf("login: %d %s", res.Code, res.Body.String())
	}
	cookies := res.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected one session cookie, got %d", len(cookies))
	}
	cookie := cookies[0]
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != SelfhostedAdminPath {
		t.Fatal("invalid admin cookie attributes")
	}
	if !status(cookie).Authenticated {
		t.Fatal("issued session was not recognized")
	}
	if res := request(http.MethodDelete, SelfhostedAdminPath+"/nodes/demo", "https://foreign.example.test", "", cookie); res.Code != http.StatusForbidden {
		t.Fatalf("cross-origin deletion: %d", res.Code)
	}
	if res := request(http.MethodDelete, SelfhostedAdminPath+"/session", origin, "", cookie); res.Code != http.StatusNoContent {
		t.Fatalf("logout: %d", res.Code)
	}
	if status(cookie).Authenticated {
		t.Fatal("logged-out session was still recognized")
	}
}

func TestSelfhostedAdminDisabledByDefault(t *testing.T) {
	t.Parallel()
	router, err := NewSelfhostedAdminHandler("", "", "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	status := httptest.NewRecorder()
	router.ServeHTTP(status, httptest.NewRequest(http.MethodGet, SelfhostedAdminPath+"/session", nil))
	var state adminSessionStatus
	if status.Code != http.StatusOK || json.Unmarshal(status.Body.Bytes(), &state) != nil || state.Enabled || state.Authenticated {
		t.Fatalf("unexpected disabled status: %d %s", status.Code, status.Body.String())
	}
	publish := httptest.NewRecorder()
	router.ServeHTTP(publish, httptest.NewRequest(http.MethodPost, SelfhostedAdminPath+"/publishers/demo/nodes/demo/versions", nil))
	if publish.Code != http.StatusServiceUnavailable {
		t.Fatalf("publish on disabled management: %d", publish.Code)
	}
	if _, err := NewSelfhostedAdminHandler("invalid", "", "", nil, nil); err == nil {
		t.Fatal("invalid admin key unexpectedly accepted")
	}
}

func TestSelfhostedAdminPasswordConfiguration(t *testing.T) {
	t.Parallel()

	base := &url.URL{Scheme: "https", Host: "registry.example.test"}
	for _, tc := range []struct {
		name     string
		key      string
		password string
		base     *url.URL
	}{
		{name: "short", password: "1234567", base: base},
		{name: "long", password: strings.Repeat("é", 37), base: base},
		{name: "both", key: strings.Repeat("ab", 32), password: "12345678", base: base},
		{name: "missing origin", password: "12345678"},
		{name: "insecure origin", password: "12345678", base: &url.URL{Scheme: "http", Host: base.Host}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewSelfhostedAdminHandler(tc.key, tc.password, "", tc.base, nil); err == nil {
				t.Fatal("invalid admin configuration unexpectedly accepted")
			}
		})
	}
	if _, err := NewSelfhostedAdminHandler("", strings.Repeat("é", 4), "", base, nil); err != nil {
		t.Fatalf("8-byte admin password rejected: %v", err)
	}
}
