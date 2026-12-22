// Package logx keeps recent diagnostics in memory for the PC management page
// and fans out a "state changed" signal to its SSE subscribers.
package main

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

type Logger struct {
	mu    sync.Mutex
	lines []string
	subs  map[chan struct{}]struct{}
}

func newLogger() *Logger {
	return &Logger{lines: make([]string, 0, 400), subs: make(map[chan struct{}]struct{})}
}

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

// Subscribe returns a buffered channel and an unsubscribe function. Drops are
// safe: a subscriber that is behind will still see the latest state on its
// next refresh, so notifications never block the background worker.
func (l *Logger) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	l.mu.Lock()
	l.subs[ch] = struct{}{}
	l.mu.Unlock()
	return ch, func() {
		l.mu.Lock()
		delete(l.subs, ch)
		l.mu.Unlock()
	}
}

func (l *Logger) Notify() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for ch := range l.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
