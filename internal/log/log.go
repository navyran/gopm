// Package log adapts the legacy package-level logging API to log/slog.
package log

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
)

func output(level slog.Level, message string) {
	slog.Default().Log(context.Background(), level, strings.TrimSuffix(message, "\n"))
}

func Debug(v ...any)                 { output(slog.LevelDebug, fmt.Sprint(v...)) }
func Debugf(format string, v ...any) { output(slog.LevelDebug, fmt.Sprintf(format, v...)) }
func Info(v ...any)                  { output(slog.LevelInfo, fmt.Sprint(v...)) }
func Infof(format string, v ...any)  { output(slog.LevelInfo, fmt.Sprintf(format, v...)) }
func Warn(v ...any)                  { output(slog.LevelWarn, fmt.Sprint(v...)) }
func Warnf(format string, v ...any)  { output(slog.LevelWarn, fmt.Sprintf(format, v...)) }
func Error(v ...any)                 { output(slog.LevelError, fmt.Sprint(v...)) }
func Errorf(format string, v ...any) { output(slog.LevelError, fmt.Sprintf(format, v...)) }
func Print(v ...any)                 { Info(v...) }
func Printf(format string, v ...any) { Infof(format, v...) }
func Println(v ...any)               { output(slog.LevelInfo, fmt.Sprintln(v...)) }
func Fatal(v ...any)                 { Error(v...); os.Exit(1) }
func Fatalf(format string, v ...any) { Errorf(format, v...); os.Exit(1) }
func Fatalln(v ...any)               { output(slog.LevelError, fmt.Sprintln(v...)); os.Exit(1) }
