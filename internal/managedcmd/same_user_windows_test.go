//go:build windows

package managedcmd

import (
	"bytes"
	"os/user"
	"strings"
	"testing"
)

// TestWindowsCurrentAccountCanStart 验证当前账号的全名及可解析的本地短名均不触发身份切换且命令可运行。
func TestWindowsCurrentAccountCanStart(t *testing.T) {
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	names := []string{account.Username}
	if _, short, ok := strings.Cut(account.Username, `\`); ok {
		if alias, err := user.Lookup(short); err == nil && alias.Uid == account.Uid {
			names = append(names, short)
		}
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			cmd := CommandString("echo current-account-ok")
			var output bytes.Buffer
			cmd.Stdout = &output
			if err := cmd.SetUser(name); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(output.String()) != "current-account-ok" {
				t.Fatalf("unexpected command output: %q", output.String())
			}
		})
	}
}

// TestWindowsOtherAccountRemainsRejected 验证普通执行令牌不能因为用户名非空而切换到 SYSTEM。
func TestWindowsOtherAccountRemainsRejected(t *testing.T) {
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	other, err := user.LookupId("S-1-5-18")
	if err != nil {
		t.Skip("SYSTEM account lookup is unavailable")
	}
	if other.Uid == current.Uid {
		t.Skip("test requires an account other than SYSTEM")
	}
	if err := CommandString("echo must-not-run").SetUser(other.Username); err == nil {
		t.Fatal("switching to a different Windows SID must remain unsupported")
	}
}

// TestWindowsInvalidAccountIsRejected 验证不存在的账号名不会静默降级成当前账号。
func TestWindowsInvalidAccountIsRejected(t *testing.T) {
	if err := CommandString("echo must-not-run").SetUser("gopm-no-such-account-7fca4d6e"); err == nil {
		t.Fatal("an unknown Windows account must be rejected")
	}
}
