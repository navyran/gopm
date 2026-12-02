//go:build windows

package main

import (
	"context"
	"net/http/httptest"
	"os/user"
	"slices"
	"testing"
)

// TestWindowsCurrentAccountConfigAndActions 验证同账号配置可保存、可启停，同时不宣称支持切换 Windows 身份。
func TestWindowsCurrentAccountConfigAndActions(t *testing.T) {
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	pg := Program{Name: "same-windows-account", Command: "ping -n 30 127.0.0.1 >nul", Dir: t.TempDir(), User: account.Username}
	if err := validateAppConfig(pg); err != nil {
		t.Fatalf("current Windows account configuration rejected: %v", err)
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
	if status.Capabilities.UserSwitching {
		t.Fatal("current-account support must not advertise user switching")
	}
	for _, action := range []string{"start", "stop", "restart"} {
		if !slices.Contains(status.Capabilities.Actions, action) {
			t.Fatalf("current-account application lacks %s action: %v", action, status.Capabilities.Actions)
		}
	}
}
