package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/navyran/gopm/internal/log"
	"github.com/urfave/cli"
)

const appID = "app_8Gji4eEAdDx"

var (
	version          string = "master"
	cfg              Configuration
	activeConfigPath string
)

func checkServerStatus() error {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(cfg.Client.ServerURL + "/api/v1/auth/status")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var status struct {
		Protected *bool `json:"protected"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&status) != nil || status.Protected == nil {
		return fmt.Errorf("gopm status unavailable (HTTP %d)", resp.StatusCode)
	}
	return nil
}

func main() {
	var defaultConfigPath = filepath.Join(defaultGopmDir, "conf/config.yml")

	app := cli.NewApp()
	app.Name = "gopm"
	app.Version = version
	app.Usage = "golang port of python-supervisor"
	app.Before = func(c *cli.Context) error {
		var err error
		cfgPath := c.GlobalString("conf")
		if c.IsSet("conf") {
			cfgPath = c.String("conf")
		}
		activeConfigPath, err = filepath.Abs(cfgPath)
		if err != nil {
			return err
		}
		if c.Args().First() == "update-self" {
			return nil
		}
		cfg, err = readConf(activeConfigPath)
		if err != nil {
			log.Fatal(err)
		}
		publishRuntimeConfig(cfg)
		return nil
	}
	app.Authors = []cli.Author{
		cli.Author{
			Name:  "codeskyblue",
			Email: "codeskyblue@gmail.com",
		},
	}
	app.Flags = []cli.Flag{
		cli.StringFlag{
			Name:  "conf, c",
			Usage: "config file",
			Value: defaultConfigPath,
		},
	}
	app.Commands = []cli.Command{
		{
			Name:  "start-server",
			Usage: "Start supervisor and run in background",
			Flags: []cli.Flag{
				cli.BoolFlag{
					Name:  "foreground, f",
					Usage: "start in foreground",
				},
				cli.BoolFlag{
					Name:  "resume",
					Usage: "restore the saved running/stopped state; refuse a missing or mismatched snapshot",
				},
				cli.StringFlag{
					Name:  "conf, c",
					Usage: "config file",
					Value: defaultConfigPath,
				},
			},
			Action: actionStartServer,
		},
		{
			Name:    "status",
			Aliases: []string{"st"},
			Usage:   "Show program status",
			Action:  actionStatus,
		},
		{
			Name:   "start",
			Usage:  "Start program",
			Action: actionStart,
		},
		{
			Name:   "stop",
			Usage:  "Stop program",
			Action: actionStop,
		},
		{
			Name:  "recover-account",
			Usage: "Recover the administrator account while the local server is stopped",
			Flags: []cli.Flag{
				cli.StringFlag{Name: "username", Usage: "administrator username"},
				cli.BoolFlag{Name: "discard-damaged-security", Usage: "replace unreadable security state and invalidate its API Keys"},
			},
			Action: actionRecoverAccount,
		},
		{
			Name:   "reload",
			Usage:  "Reload config file",
			Action: actionReload,
		},
		{
			Name:  "shutdown",
			Usage: "Shutdown server",
			Flags: []cli.Flag{
				cli.BoolFlag{
					Name:  "restart, r",
					Usage: "clean up managed processes and restart server",
				},
			},
			Action: actionShutdown,
		},
		{
			Name:    "conftest",
			Aliases: []string{"t"},
			Usage:   "Test if config file is valid",
			Action:  actionConfigTest,
		},
		{
			Name:  "update-self",
			Usage: "Update gopm itself",
			Flags: []cli.Flag{
				cli.StringFlag{
					Name:  "channel, c",
					Usage: "update channel name, stable or dev",
					Value: "stable",
				},
				cli.BoolFlag{
					Name:  "yes, y",
					Usage: "Install without prompting for confirmation",
				},
				cli.BoolFlag{
					Name:  "check",
					Usage: "Check for a compatible release without installing it",
				},
				cli.BoolFlag{
					Name:  "allow-unversioned",
					Usage: "Allow installation over a build without a comparable release version",
				},
			},
			Action: actionUpdateSelf,
		},
		{
			Name:   "edit",
			Usage:  "Edit config file",
			Action: actionEdit,
		},
		{
			Name:    "version",
			Usage:   "Show version",
			Aliases: []string{"v"},
			Action:  actionVersion,
		},
	}
	if err := app.Run(os.Args); err != nil {
		// Returned parser/transport errors may contain configuration secrets.
		fmt.Fprintln(os.Stderr, "gopm: command failed")
		os.Exit(1)
	}
}
