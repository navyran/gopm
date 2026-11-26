package main

import (
	"encoding/json"
	"fmt"
	"io/ioutil"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	// "github.com/franela/goreq"
	"github.com/goji/httpauth"
	"github.com/urfave/cli"
)

func postForm(pathname string, data url.Values) (r JSONResponse, err error) {
	request, err := http.NewRequest(http.MethodPost, cfg.Client.ServerURL+pathname, strings.NewReader(data.Encode()))
	if err != nil {
		return r, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cfg.Server.HttpAuth.Enabled {
		request.SetBasicAuth(cfg.Server.HttpAuth.User, cfg.Server.HttpAuth.Password)
	}
	resp, err := (&http.Client{Timeout: 40 * time.Second}).Do(request)
	if err != nil {
		return r, err
	}
	defer resp.Body.Close()
	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return r, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return r, fmt.Errorf("POST %s: HTTP %d: %s", pathname, resp.StatusCode, body)
	}
	if pathname == "/api/restart" {
		var operation RestartOperation
		if err = json.Unmarshal(body, &operation); err != nil {
			return r, err
		}
		return JSONResponse{Status: 0, Value: operation}, nil
	}
	err = json.Unmarshal(body, &r)
	if err != nil {
		return r, fmt.Errorf("POST %v %v", strconv.Quote(pathname), string(body))
	}
	return r, nil
}

func actionStartServer(c *cli.Context) error {
	if c.Bool("foreground") && os.Getenv("GOPM_WORKER") != "1" {
		return runGuardian(activeConfigPath)
	}
	suv, hdlr, err := newSupervisorHandler()
	if err != nil {
		log.Fatal(err)
	}

	if c.Bool("foreground") {
		if err = newDistributed(suv, hdlr); err != nil {
			log.Fatal(err)
		}
	}

	auth := cfg.Server.HttpAuth
	if auth.Enabled {
		hdlr = httpauth.SimpleBasicAuth(auth.User, auth.Password)(hdlr)
	}
	http.Handle("/", hdlr)

	addr := cfg.Server.Addr
	if c.Bool("foreground") {
		stopGuardian, err := workerStartGuardian(suv.controlProbe)
		if err != nil {
			return err
		}
		defer stopGuardian()
		suv.catchExitSignal()
		if err := suv.AutoStartPrograms(); err != nil {
			return err
		}
		log.Printf("server listen on %v", addr)
		server := &http.Server{Addr: addr, Handler: nil, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
		err = server.ListenAndServe()
		cleanupErr := suv.Close()
		if cleanupErr != nil {
			return cleanupErr
		}
		return err
	} else {
		if checkServerStatus() == nil {
			fmt.Println("server is already running")
			return nil
		}
		logPath := filepath.Join(defaultGopmDir, "gopm.log")
		logFd, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			log.Fatalf("create file %s failed: %v", logPath, err)
		}
		defer logFd.Close()
		cmd := exec.Command(os.Args[0], "--conf", activeConfigPath, "start-server", "-f")
		cmd.Stdout = logFd
		cmd.Stderr = logFd
		err = cmd.Start()
		if err != nil {
			log.Fatal(err)
		}
		if err := atomicSave(filepath.Join(defaultGopmDir, "gopm.pid"), []byte(strconv.Itoa(cmd.Process.Pid))); err != nil {
			cmd.Process.Kill()
			cmd.Wait()
			return err
		}
		select {
		case err = <-GoFunc(cmd.Wait):
			log.Fatalf("server started failed, %v", err)
		case <-time.After(200 * time.Millisecond):
			showAddr := addr
			if strings.HasPrefix(addr, ":") {
				showAddr = "0.0.0.0" + addr
			}
			fmt.Printf("server started, listening on %s\n", showAddr)
		}
	}
	return nil
}

func clientRequest(method, path string) (*http.Response, error) {
	request, err := http.NewRequest(method, cfg.Client.ServerURL+path, nil)
	if err != nil {
		return nil, err
	}
	if cfg.Server.HttpAuth.Enabled {
		request.SetBasicAuth(cfg.Server.HttpAuth.User, cfg.Server.HttpAuth.Password)
	}
	response, err := (&http.Client{Timeout: 40 * time.Second}).Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		response.Body.Close()
		return nil, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	return response, nil
}

func actionStatus(c *cli.Context) error {
	// res, err := goreq.Request{
	// 	Uri: cfg.Client.ServerURL + "/api/programs",
	// }.Do()
	res, err := clientRequest(http.MethodGet, "/api/programs")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var programs = make([]struct {
		Program Program `json:"program"`
		Status  string  `json:"status"`
	}, 0)
	// if err := res.Body.FromJsonTo(&programs); err != nil {
	// 	return err
	// }
	if err := json.NewDecoder(res.Body).Decode(&programs); err != nil {
		return err
	}
	format := "%-23s\t%-8s\n"
	fmt.Printf(format, "PROGRAM NAME", "STATUS")
	for _, p := range programs {
		fmt.Printf(format, p.Program.Name, p.Status)
	}
	return nil
}

// cmd: <start|stop>
func programOperate(cmd, name string) (err error, success bool) {
	// res, err := goreq.Request{
	// 	Method: "POST",
	// 	Uri:    cfg.Client.ServerURL + "/api/programs/" + name + "/" + cmd,
	// }.Do()

	res, err := clientRequest(http.MethodPost, "/api/programs/"+url.PathEscape(name)+"/"+cmd)
	if err != nil {
		return err, false
	}
	defer res.Body.Close()
	var v = struct {
		Status int `json:"status"`
	}{}
	// if err = res.Body.FromJsonTo(&v); err != nil {
	// 	return
	// }
	if err = json.NewDecoder(res.Body).Decode(&v); err != nil {
		return
	}
	success = v.Status == 0
	return
}

func actionStart(c *cli.Context) (err error) {
	name := c.Args().First()
	err, success := programOperate("start", name)
	if err != nil {
		return
	}
	if success {
		fmt.Println("Started")
	} else {
		fmt.Println("Start failed")
	}
	return nil
}

func actionStop(c *cli.Context) (err error) {
	name := c.Args().First()
	err, success := programOperate("stop", name)
	if err != nil {
		return
	}
	if !success {
		fmt.Println("Stop failed")
	}
	return nil
}

func actionShutdown(c *cli.Context) error {
	restart := c.Bool("restart")
	path := "/api/shutdown"
	if restart {
		path = "/api/restart"
	}
	ret, err := postForm(path, nil)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(ret.Value)
	return nil
}

func actionUpdateSelf(c *cli.Context) error {
	return githubUpdate(c.Bool("yes"))
}

func actionEdit(c *cli.Context) error {
	cmd := exec.Command("vim", filepath.Join(os.Getenv("HOME"), ".gopm/programs.yml"))
	cmd.Stdout = os.Stdout
	cmd.Stdin = os.Stdin
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func actionVersion(c *cli.Context) error {
	fmt.Printf("gopm version %s\n", version)
	return nil
}

func actionReload(c *cli.Context) error {
	ret, err := postForm("/api/reload", nil)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(ret.Value)
	return nil
}

func actionConfigTest(c *cli.Context) error {
	if _, _, err := newSupervisorHandler(); err != nil {
		log.Fatal(err)
	}
	log.Println("test is successful")
	return nil
}
