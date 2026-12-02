package main

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

var controlPasswordPolicyCases = []struct {
	name     string
	password string
	valid    bool
}{
	{name: "six digits", password: "123456"},
	{name: "seven digits", password: "1234567", valid: true},
	{name: "lowercase only", password: "abcdefg", valid: true},
	{name: "uppercase only", password: "ABCDEFG", valid: true},
	{name: "symbols only", password: "!!!!!!!", valid: true},
	{name: "six Unicode characters", password: "一二三四五六"},
	{name: "seven Unicode characters", password: "一二三四五六七", valid: true},
	{name: "six emoji", password: strings.Repeat("😀", 6)},
	{name: "seven emoji", password: strings.Repeat("😀", 7), valid: true},
	{name: "512 ASCII bytes", password: strings.Repeat("a", 512), valid: true},
	{name: "513 ASCII bytes", password: strings.Repeat("a", 513)},
	{name: "512 Unicode bytes", password: strings.Repeat("界", 170) + "ab", valid: true},
	{name: "513 Unicode bytes", password: strings.Repeat("界", 171)},
}

func TestControlPasswordPolicy(t *testing.T) {
	for _, tc := range controlPasswordPolicyCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validControlCredentials("admin", tc.password); got != tc.valid {
				t.Fatalf("validControlCredentials = %v, want %v", got, tc.valid)
			}
		})
	}
	for _, tc := range []struct {
		name     string
		username string
		valid    bool
	}{
		{name: "empty username"},
		{name: "128 byte username", username: strings.Repeat("a", 128), valid: true},
		{name: "129 byte username", username: strings.Repeat("a", 129)},
		{name: "128 byte Unicode username", username: strings.Repeat("界", 42) + "ab", valid: true},
		{name: "129 byte Unicode username", username: strings.Repeat("界", 43)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validControlCredentials(tc.username, "1234567"); got != tc.valid {
				t.Fatalf("username validation = %v, want %v", got, tc.valid)
			}
		})
	}
}

func TestControlPasswordPolicyPaths(t *testing.T) {
	for _, path := range []string{"setup", "change", "recovery"} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range controlPasswordPolicyCases {
				t.Run(tc.name, func(t *testing.T) {
					root := t.TempDir()
					securityPath := filepath.Join(root, "security.json")
					a, err := openControlAuth(securityPath, "", "", false)
					if err != nil {
						t.Fatal(err)
					}
					f := &authFixture{t: t, Handler: a.wrap(http.NotFoundHandler())}
					switch path {
					case "setup", "change":
						endpoint := "/api/v1/auth/setup"
						input := controlCredentials{Username: "admin", Password: tc.password}
						if path == "change" {
							f.setup()
							endpoint = "/api/v1/auth/password"
							input = controlCredentials{Password: "test-password-not-for-use", NewPassword: tc.password}
						}
						response := f.call(http.MethodPost, endpoint, input, "")
						want := http.StatusBadRequest
						if tc.valid {
							want = http.StatusNoContent
						}
						expectAuthStatus(t, response, want)
						if !tc.valid && (!strings.Contains(response.Body.String(), "at least 7 Unicode characters") || !strings.Contains(response.Body.String(), "at most 512 bytes")) {
							t.Fatalf("missing password policy in response: %s", response.Body.String())
						}
					case "recovery":
						f.setup()
						configPath := filepath.Join(root, "config.yml")
						if err := writeInstanceConfig(configPath, defaultConfiguration()); err != nil {
							t.Fatal(err)
						}
						err := recoverControlAccount(configPath, "admin", tc.password, false)
						if tc.valid && err != nil {
							t.Fatal(err)
						}
						if !tc.valid && (err == nil || !strings.Contains(err.Error(), "at least 7 Unicode characters") || !strings.Contains(err.Error(), "at most 512 bytes")) {
							t.Fatalf("expected password policy rejection, got %v", err)
						}
					}

					persisted, err := openControlAuth(securityPath, "", "", false)
					if err != nil {
						t.Fatal(err)
					}
					password := tc.password
					if !tc.valid {
						if path == "setup" {
							if persisted.disk.Username != "" {
								t.Fatal("rejected password configured an account")
							}
							return
						}
						password = "test-password-not-for-use"
					}
					login := &authFixture{t: t, Handler: persisted.wrap(http.NotFoundHandler())}
					expectAuthStatus(t, login.call(http.MethodPost, "/api/v1/auth/login", controlCredentials{Username: "admin", Password: password}, ""), http.StatusNoContent)
				})
			}
		})
	}
}
