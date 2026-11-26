package main

import (
	"errors"
	"os"

	"gopkg.in/yaml.v2"
)

type Configuration struct {
	Server struct {
		HttpAuth struct {
			Enabled  bool   `yaml:"enabled"`
			User     string `yaml:"username"`
			Password string `yaml:"password"`
		} `yaml:"httpauth"`
		Addr   string `yaml:"addr"`
		Name   string `yaml:"name"`
		Master string `yaml:"master"`
	} `yaml:"server,omitempty"`
	Notifications Notifications `yaml:"notifications,omitempty" json:"-"`
	Client        struct {
		ServerURL string `yaml:"server_url"`
	}
}

// readConf 仅首次创建默认配置，读取已有配置不重写用户文件。
func readConf(filename string) (c Configuration, err error) {
	c.Server.Addr = ":11313"
	c.Client.ServerURL = "http://localhost:11313"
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
	return c, err
}
