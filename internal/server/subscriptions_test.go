package server

import (
	"io"
	"strings"
	"testing"
)

func TestSubscriptionNames(t *testing.T) {
	e := setupAuto(t)
	before := e.srv.keys.Data()
	admin := map[string]string{"X-Cap-Admin": e.adminTok}
	const body = `{"name":"Home office","aliases":["lab","test-1"]}`
	for _, test := range []struct {
		path, body string
		auth       map[string]string
		status     int
	}{
		{"alt", body, map[string]string{"Authorization": "Bearer " + e.srv.viewTok}, 401},
		{"alt", body, map[string]string{"Authorization": "Bearer " + e.clientTok}, 401},
		{"alt", body, admin, 200},
		{"codex", `{"name":"Bad","aliases":["LAB"]}`, admin, 400},
		{"codex", `{"name":"LAB"}`, admin, 400},
		{"codex", `{"name":"Bad","short":"Alt"}`, admin, 400},
		{"codex", `{"name":"Bad","aliases":["CLAUDE"]}`, admin, 400},
		{"codex", `{"name":"Bad","aliases":["--flag"]}`, admin, 400},
		{"codex", `{"name":"Bad","aliases":["other","Other"]}`, admin, 400},
		{"alt", `{"name":"Change","dir":"elsewhere"}`, admin, 400},
		{"missing", body, admin, 400},
	} {
		resp := e.do(t, "POST", "/api/subscriptions/"+test.path, test.auth, test.body)
		resp.Body.Close()
		if resp.StatusCode != test.status {
			t.Fatalf("editing %s: status %d, want %d", test.path, resp.StatusCode, test.status)
		}
	}
	after := e.srv.keys.Data()
	sub := after.Sub("alt")
	if sub.Name != "Home office" || strings.Join(sub.Aliases, ",") != "lab,test-1,alt" || sub.Dir != before.Sub("alt").Dir || after.Sub("codex").Name != before.Sub("codex").Name {
		t.Fatal("account update lost data")
	}
	resp := e.do(t, "GET", "/api/subscriptions", admin, "")
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "test-1") || strings.Contains(string(b), `"short"`) || strings.Contains(string(b), `"dir"`) || strings.Contains(string(b), e.adminTok) {
		t.Fatal("invalid subscription document")
	}
}
