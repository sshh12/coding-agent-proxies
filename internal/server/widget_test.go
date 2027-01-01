package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWidgetControl(t *testing.T) {
	e := setup(t, 0)
	s := e.srv
	request := func(method, url, body, admin, token string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1"+url, strings.NewReader(body))
		r.Header.Set("X-Cap-Admin", admin)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d", method, url, w.Code, want)
		}
		return w.Body.String()
	}
	const path = "/api/widget"
	if strings.Contains(request("GET", "/", "", "", "", 200), "widget-toggle") {
		t.Fatal("toggle shown without widget")
	}
	request("POST", path, `{"enabled":true}`, e.adminTok, "", 404)

	on := false
	s.widget = &widgetControl{
		running: func() (bool, error) { return on, nil },
		set:     func(enabled bool) error { on = enabled; return nil },
	}
	if !strings.Contains(request("GET", "/", "", "", "", 200), "widget-toggle") {
		t.Fatal("toggle missing")
	}
	for _, token := range []string{"", s.viewTok, e.clientTok} {
		request("GET", path, "", "", token, http.StatusUnauthorized)
		request("POST", path, `{"enabled":true}`, "", token, http.StatusUnauthorized)
	}
	for _, body := range []string{`{}`, `{"enabled":null}`, `{"enabled":"yes"}`, `{"enabled":true,"command":"other"}`} {
		request("POST", path, body, e.adminTok, "", 400)
	}
	if on {
		t.Fatal("unauthorized or malformed request started the widget")
	}
	request("POST", path, `{"enabled":true}`, e.adminTok, "", 200)
	if !on || !strings.Contains(request("GET", path, "", e.adminTok, "", 200), `"enabled": true`) {
		t.Fatal("widget should be running")
	}
	s.widget.set = func(bool) error { return errors.New("failed") }
	request("POST", path, `{"enabled":false}`, e.adminTok, "", 500)
	s.widget.set = func(bool) error { return nil } // reported success but still running
	request("POST", path, `{"enabled":false}`, e.adminTok, "", 500)
	on = false // exited from the tray
	if !strings.Contains(request("GET", path, "", e.adminTok, "", 200), `"enabled": false`) {
		t.Fatal("widget should be off")
	}
}
