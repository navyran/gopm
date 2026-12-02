package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/navyran/gopm/internal/guardian"
	"github.com/navyran/gopm/internal/log"
	"github.com/urfave/cli"
)

func scrubLegacyConfig(path string, config *Configuration) error {
	legacy := &config.Server.HttpAuth
	if !legacy.Enabled && !legacy.Compatibility && legacy.User == "" && legacy.Password == "" {
		return nil
	}
	legacy.Enabled, legacy.Compatibility = false, false
	legacy.User, legacy.Password = "", ""
	config.Version = settingsVersion(*config) + 1
	return writeInstanceConfig(path, *config)
}

func (a *controlAuth) purgeLegacyLocked() {
	a.legacyBasic = false
	a.legacyUser, a.legacyPassword = "", ""
	if a.clearLegacy != nil && a.clearLegacy() != nil {
		log.Warn("could not remove legacy plaintext credentials; cleanup will be retried")
	}
}

func recoverControlAccount(configPath, username, password string, discardDamaged bool) error {
	if !validControlCredentials(username, password) {
		return errors.New(controlCredentialsRequirement)
	}
	return guardian.WithOfflineInstance(configPath, func() error {
		config, err := readConf(configPath)
		if err != nil {
			return errors.New("could not read instance configuration")
		}
		path := filepath.Join(filepath.Dir(configPath), "security.json")
		auth, err := openControlAuth(path, "", "", false)
		if errors.Is(err, errInvalidSecurityState) && discardDamaged {
			// With no trustworthy Key records, invalidate all such credentials.
			auth = &controlAuth{path: path, disk: controlDisk{Version: 1, Keys: map[string]controlKey{}}}
			err = nil
		}
		if err != nil {
			return err
		}
		next, err := updateControlPassword(auth.disk, username, password)
		if err != nil || auth.saveLocked(next) != nil {
			return errors.New("could not write recovered account")
		}
		if scrubLegacyConfig(configPath, &config) != nil {
			log.Warn("account recovered; legacy plaintext cleanup will be retried at next startup")
		}
		return nil
	})
}

func actionRecoverAccount(c *cli.Context) error {
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice != 0 {
		return cli.NewExitError("pipe the new password to standard input from a trusted source", 1)
	}
	input, err := io.ReadAll(io.LimitReader(os.Stdin, 515))
	if err != nil || len(input) > 514 {
		return cli.NewExitError("invalid password input", 1)
	}
	password := strings.TrimSuffix(strings.TrimSuffix(string(input), "\n"), "\r")
	err = recoverControlAccount(activeConfigPath, strings.TrimSpace(c.String("username")), password, c.Bool("discard-damaged-security"))
	if err != nil {
		return cli.NewExitError(fmt.Sprintf("account recovery failed: %v", err), 1)
	}
	fmt.Println("Administrator account recovered. Start gopm and sign in with the new password.")
	return nil
}
