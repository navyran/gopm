package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli"
)

func postForm(pathname string, data url.Values) (r JSONResponse, err error) {
	request, err := http.NewRequest(http.MethodPost, cfg.Client.ServerURL+pathname, strings.NewReader(data.Encode()))
	if err != nil {
		return r, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	setClientCredential(request, os.Getenv("GOPM_API_KEY"))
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
	if c.Bool("foreground") {
		if guardianEnabled() {
			return serveGopm()
		}
		return runGuardianWithRecovery(activeConfigPath, c.Bool("resume"))
	}
	return startServerInBackground(c.Bool("resume"))
}

func serveGopm() error {
	suv, router, err := newSupervisorHandler()
	if err != nil {
		log.Print("gopm: could not load the program configuration")
		return err
	}
	suv.recoveryID = workerRecoveryID()
	suv.ownershipReviewPending = os.Getenv("GOPM_GUARDIAN_DEFER_AUTOSTART") == "true"
	hdlr, err := configureControlServer(suv, router)
	if err != nil {
		log.Print("gopm: could not initialize the control server")
		return err
	}
	listener, err := openConfigListener()
	if err != nil {
		log.Print("gopm: could not bind the management listener")
		return err
	}
	defer func() {
		if listener != nil {
			_ = listener.Close()
		}
	}()
	workerInstallGuardianHooks()
	suv.catchExitSignal()
	// Only an armed listener handoff needs to decide whether to retain the
	// previous address before serving. Ordinary startup can serve immediately.
	pending, handoff := listener.(*pendingConfigListener)
	var startupErr error
	if handoff {
		startupErr = suv.AutoStartPrograms()
		if startupErr == nil {
			listener, err = finalizeConfigListener(listener)
		} else if pending.next.Server.Addr != pending.previousAddress {
			_ = listener.Close()
			listener, err = net.Listen("tcp", pending.previousAddress)
		}
		if err != nil {
			if cleanupErr := suv.Close(); cleanupErr != nil {
				return cleanupErr
			}
			return err
		}
	}
	addr := listener.Addr().String()
	log.Printf("server listen on %v", addr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go monitorWorkerStartup(ctx, suv)
	if handoff {
		if startupErr != nil {
			log.Printf("gopm: automatic program startup skipped: %s", startupErr)
		}
	} else {
		// Serialize initial intent with changes from API clients and shutdown.
		suv.opMu.Lock()
		go func() {
			defer suv.opMu.Unlock()
			if err := suv.autoStartProgramsLocked(); err != nil {
				log.Printf("gopm: automatic program startup: %s", err)
			}
		}()
	}
	server := &http.Server{Addr: addr, Handler: hdlr, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	err = server.Serve(listener)
	cancel()
	if cleanupErr := suv.Close(); cleanupErr != nil {
		return cleanupErr
	}
	return err
}

func monitorWorkerStartup(ctx context.Context, suv *Supervisor) {
	for _, warning := range suv.startupWarnings {
		log.Printf("gopm: %s", warning)
	}
	if suv.recoveryID != "" {
		if suv.ownershipReviewPending {
			log.Print("gopm: unclean previous exit; historical process ownership remains uncertain; manual program and job operations are available")
		} else {
			log.Print("gopm: unclean previous exit; historical process containers are gone")
		}
	}
	for _, warning := range strings.Split(os.Getenv("GOPM_GUARDIAN_STARTUP_WARNINGS"), "\n") {
		if warning != "" {
			log.Printf("gopm: %s", warning)
		}
	}
	stop, err := workerStartGuardian(suv.controlProbe)
	if err != nil {
		log.Printf("gopm: could not register the worker control probe; retrying: %v", err)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for err != nil {
			_ = workerReportServing()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				stop, err = workerStartGuardian(suv.controlProbe)
			}
		}
	}
	defer stop()
	<-ctx.Done()
}

func startServerInBackground(resume bool) error {
	if checkServerStatus() == nil {
		fmt.Println("server is already running")
		return nil
	}
	logPath := filepath.Join(defaultGopmDir, "gopm.log")
	logFd, logErr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if logErr == nil {
		defer logFd.Close()
	}
	cmd := exec.Command(os.Args[0], "--conf", activeConfigPath, "start-server", "-f")
	if resume {
		cmd.Args = append(cmd.Args, "--resume")
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if logErr == nil {
		cmd.Stdout, cmd.Stderr = logFd, logFd
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	pidErr := atomicSave(filepath.Join(defaultGopmDir, "gopm.pid"), []byte(strconv.Itoa(cmd.Process.Pid)))
	select {
	case err := <-GoFunc(cmd.Wait):
		return fmt.Errorf("server started failed: %w", err)
	case <-time.After(200 * time.Millisecond):
		fmt.Printf("GoPM background process started (PID %d)\n", cmd.Process.Pid)
		if logErr != nil {
			log.Print("gopm: background log is unavailable; using the inherited output streams")
		}
		if pidErr != nil {
			log.Print("gopm: could not write the background PID file")
		}
	}
	return nil
}

func clientRequest(method, path string) (*http.Response, error) {
	request, err := http.NewRequest(method, cfg.Client.ServerURL+path, nil)
	if err != nil {
		return nil, err
	}
	setClientCredential(request, os.Getenv("GOPM_API_KEY"))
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
	res, err := clientRequest(http.MethodGet, "/api/v1/apps")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var programs []appStatus
	if err := json.NewDecoder(res.Body).Decode(&programs); err != nil {
		return err
	}
	format := "%-23s\t%-8s\n"
	fmt.Printf(format, "PROGRAM ID", "STATUS")
	for _, p := range programs {
		fmt.Printf(format, p.ID, p.Status)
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
		return err
	}
	if ret.Status != 0 {
		return fmt.Errorf("shutdown could not complete")
	}
	fmt.Println(ret.Value)
	return nil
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
