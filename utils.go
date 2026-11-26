package main

import (
	"errors"
	"fmt"
	"os"

	"strings"
	"time"
)

var ErrGoTimeout = errors.New("GoTimeoutFunc")

// GoFunc 的缓冲结果允许调用者超时离开；任务本身需要自行接受取消。
func GoFunc(f func() error) chan error {
	ch := make(chan error, 1)
	go func() { ch <- f(); close(ch) }()
	return ch
}
func GoTimeoutFunc(timeout time.Duration, f func() error) chan error {
	return GoFunc(func() error { return GoTimeout(f, timeout) })
}
func GoTimeout(f func() error, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-GoFunc(f):
		return err
	case <-timer.C:
		return ErrGoTimeout
	}
}

func IsDir(dir string) bool {
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}

func UserHomeDir() string { home, _ := os.UserHomeDir(); return home }

// askForConfirmation uses Scanln to parse user input. A user must type in "yes" or "no" and
// then press enter. It has fuzzy matching, so "y", "Y", "yes", "YES", and "Yes" all count as
// confirmations. If the input is not recognized, it will ask again. The function does not return
// until it gets a valid response from the user. Typically, you should use fmt to print out a question
// before calling askForConfirmation. E.g. fmt.Println("WARNING: Are you sure? (yes/no)")
func askForConfirmation(prompt string, _default bool) bool {
	var response string
	fmt.Print(prompt)
	_, err := fmt.Scanln(&response)
	if err != nil {
		return _default
	}
	okayResponses := []string{"y", "Y", "yes", "Yes", "YES"}
	nokayResponses := []string{"n", "N", "no", "No", "NO"}
	if containsString(okayResponses, response) {
		return true
	} else if containsString(nokayResponses, response) {
		return false
	} else {
		return askForConfirmation(prompt, _default)
	}
}

// You might want to put the following two functions in a separate utility package.

// posString returns the first index of element in slice.
// If slice does not contain element, returns -1.
func posString(slice []string, element string) int {
	for index, elem := range slice {
		if elem == element {
			return index
		}
	}
	return -1
}

// containsString returns true iff slice contains element
func containsString(slice []string, element string) bool {
	return !(posString(slice, element) == -1)
}

func StringFormat(format string, m map[string]interface{}) string {
	for k, v := range m {
		format = strings.Replace(format, "{"+k+"}", fmt.Sprintf("%v", v), -1)
	}
	return format
}
