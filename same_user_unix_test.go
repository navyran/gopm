//go:build !windows

package main

import (
	"context"
	"net/http/httptest"
	"os/user"
	"slices"
	"testing"
)

// TestSameAccountConfigAndActions 验证同账号配置可保存且管理页提供启停操作。
func TestSameAccountConfigAndActions(t *testing.T) {
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	pg := Program{Name: "same-account", Command: "sleep 30", Dir: t.TempDir(), User: account.Username}
	if err := validateAppConfig(pg); err != nil {
		t.Fatalf("same-account configuration rejected: %v", err)
	}
	s, _ := newAppAPIFixture(t)
	putAppAPIFixture(t, s, pg)
	p, ok := s.getProcess(pg.Name)
	if !ok {
		t.Fatal("fixture process missing")
	}
	r := httptest.NewRequest("GET", "/api/v1/apps", nil)
	r = r.WithContext(context.WithValue(r.Context(), controlContextKey{}, controlPrincipal{Admin: true}))
	status := (&appAPI{s: s}).status(r, p)
	for _, action := range []string{"start", "stop", "restart"} {
		if !slices.Contains(status.Capabilities.Actions, action) {
			t.Fatalf("same-account app lacks %s action: %v", action, status.Capabilities.Actions)
		}
	}
}
