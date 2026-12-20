// Package logx is a tiny leveled logger with an in-memory ring buffer so the
// PC management page can show diagnostics without shipping log files around.
package logx

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

type Logger struct {
	mu    sync.Mutex
	lines []string
}

func New() *Logger { return &Logger{lines: make([]string, 0, 400)} }

func (l *Logger) log(level, format string, args ...any) {
	line := fmt.Sprintf("%s [%s] %s", time.Now().Format("01-02 15:04:05"), level, fmt.Sprintf(format, args...))
	l.mu.Lock()
	l.lines = append(l.lines, line)
	if len(l.lines) > 400 {
		l.lines = append([]string(nil), l.lines[len(l.lines)-400:]...)
	}
	l.mu.Unlock()
	fmt.Println(line)
}

func (l *Logger) Info(f string, a ...any)  { l.log("INFO", f, a...) }
func (l *Logger) Warn(f string, a ...any)  { l.log("WARN", f, a...) }
func (l *Logger) Error(f string, a ...any) { l.log("ERRO", f, a...) }

func (l *Logger) Recent(n int) []string {
	if n <= 0 {
		n = 30
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > len(l.lines) {
		n = len(l.lines)
	}
	out := make([]string, 0, n)
	for _, s := range l.lines[len(l.lines)-n:] {
		out = append(out, strings.TrimRight(s, "\n"))
	}
	return out
}
