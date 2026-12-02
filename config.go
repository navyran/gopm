package main

import (
	"errors"
	"net"
	"os"
	"sync/atomic"

	"gopkg.in/yaml.v2"
)

type Configuration struct {
	Server struct {
		HttpAuth struct {
			Enabled       bool   `yaml:"enabled"`
			User          string `yaml:"username"`
			Password      string `yaml:"password"`
			Compatibility bool   `yaml:"compatibility,omitempty"`
		} `yaml:"httpauth" json:"-"`
		Addr   string `yaml:"addr"`
		Name   string `yaml:"name"`
		Master string `yaml:"master"`
	} `yaml:"server,omitempty"`
	Version       uint64          `yaml:"settings_version,omitempty" json:"-"`
	AllowRemote   bool            `yaml:"allow_remote,omitempty" json:"-"`
	Log           LogPolicy       `yaml:"log,omitempty" json:"-"`
	Notifications Notifications   `yaml:"notifications,omitempty" json:"-"`
	PendingListen *StagedListener `yaml:"pending_listener,omitempty" json:"-"`
	ListenError   string          `yaml:"listener_error,omitempty" json:"-"`
	Client        struct {
		ServerURL string `yaml:"server_url"`
	}
}

// Startup owns cfg. HTTP writes publish immutable snapshots after persistence.
var liveConfiguration atomic.Pointer[Configuration]

func runtimeConfigSnapshot() Configuration {
	if config := liveConfiguration.Load(); config != nil {
		return *config
	}
	return cfg
}

func publishRuntimeConfig(config Configuration) { liveConfiguration.Store(&config) }

func defaultConfiguration() (config Configuration) {
	config.Server.Addr = "127.0.0.1:11313"
	config.Client.ServerURL = "http://localhost:11313"
	return
}

// A legacy configuration may already bind to a non-loopback interface.
func externallyBoundListener(address string) bool {
	host, _, err := net.SplitHostPort(address)
	return err == nil && host != "localhost" && !net.ParseIP(host).IsLoopback()
}

// readConf 仅首次创建默认配置，读取已有配置不重写用户文件。
func readConf(filename string) (c Configuration, err error) {
	c = defaultConfiguration()
	data, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) {
		data, err = yaml.Marshal(c)
		if err == nil {
			err = atomicSave(filename, data)
		}
		return c, err
	}
	if err != nil {
		return c, err
	}
	err = yaml.Unmarshal(data, &c)
	if err == nil && externallyBoundListener(c.Server.Addr) {
		c.AllowRemote = true
	}
	return c, err
}
