//go:build !windows

package managedcmd

import (
	"bytes"
	"os"
	"os/user"
	"strconv"
	"strings"
	"testing"
)

// TestSetUserCurrentAccountStarts 验证显式配置当前账号时子进程仍能启动。
func TestSetUserCurrentAccountStarts(t *testing.T) {
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cmd := CommandString("id -u")
	var output bytes.Buffer
	cmd.Stdout = &output
	if err := cmd.SetUser(account.Username); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 && cmd.SysProcAttr != nil && cmd.SysProcAttr.Credential != nil {
		t.Fatal("same account must inherit credentials rather than call setgroups")
	}
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(output.String()); got != strconv.Itoa(os.Geteuid()) {
		t.Fatalf("child uid = %q, want %d", got, os.Geteuid())
	}
}

// TestSetUserOtherAccountRequiresRoot 验证普通用户不能切换到 root。
func TestSetUserOtherAccountRequiresRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged test process")
	}
	if err := CommandString("true").SetUser("root"); err == nil {
		t.Fatal("unprivileged account change must be rejected")
	}
}
