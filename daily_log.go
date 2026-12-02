package main

import (
	"io"
	"os"
	"sync"
	"time"

	"github.com/natefinch/lumberjack"
)

// dailyLog keeps output.log as the active file and rotates before the first
// write on a new local calendar day. Lumberjack also enforces size and retention
// limits. The outer mutex serializes the date check with stdout/stderr writes.
type dailyLog struct {
	mu     sync.Mutex
	logger *lumberjack.Logger
	now    func() time.Time
	day    string
	daily  bool
	closed bool
}

// LogPolicy leaves nil fields inherited from the instance or built-in defaults.
type LogPolicy struct {
	Daily      *bool `json:"daily,omitempty" yaml:"daily,omitempty"`
	MaxSizeMB  *int  `json:"maxSizeMB,omitempty" yaml:"max_size_mb,omitempty"`
	MaxAgeDays *int  `json:"maxAgeDays,omitempty" yaml:"max_age_days,omitempty"`
	MaxBackups *int  `json:"maxBackups,omitempty" yaml:"max_backups,omitempty"`
}

func (policy LogPolicy) withOverrides(app LogPolicy) LogPolicy {
	if app.Daily != nil {
		policy.Daily = app.Daily
	}
	if app.MaxSizeMB != nil {
		policy.MaxSizeMB = app.MaxSizeMB
	}
	if app.MaxAgeDays != nil {
		policy.MaxAgeDays = app.MaxAgeDays
	}
	if app.MaxBackups != nil {
		policy.MaxBackups = app.MaxBackups
	}
	return policy
}

func newDailyLog(filename string) *dailyLog { return newPolicyLog(filename, LogPolicy{}) }

func newPolicyLog(filename string, policy LogPolicy) *dailyLog {
	logger := &lumberjack.Logger{Filename: filename, MaxSize: 1024, MaxAge: 14, MaxBackups: 14, LocalTime: true}
	if policy.MaxSizeMB != nil {
		logger.MaxSize = *policy.MaxSizeMB
	}
	if policy.MaxAgeDays != nil {
		logger.MaxAge = *policy.MaxAgeDays
	}
	if policy.MaxBackups != nil {
		logger.MaxBackups = *policy.MaxBackups
	}
	return &dailyLog{logger: logger, daily: policy.Daily == nil || *policy.Daily, now: time.Now}
}

func (l *dailyLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}
	if !l.daily {
		return l.logger.Write(p)
	}
	today := l.now().In(time.Local).Format(time.DateOnly)
	if l.day == "" {
		// Preserve same-day appends across process restarts, but archive an
		// existing file from an earlier day before adding today's output.
		info, err := os.Stat(l.logger.Filename)
		switch {
		case err == nil:
			l.day = info.ModTime().In(time.Local).Format(time.DateOnly)
		case os.IsNotExist(err):
			l.day = today
		default:
			return 0, err
		}
	}
	if l.day != today {
		if err := l.logger.Rotate(); err != nil {
			return 0, err
		}
		l.day = today
	}
	return l.logger.Write(p)
}

func (l *dailyLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	return l.logger.Close()
}
