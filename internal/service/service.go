// Package service owns the unattended PC behaviour: periodic scans and the
// daily playlist job. None of it requires user interaction.
package service

import (
	"sync"
	"time"

	"mping/internal/config"
	"mping/internal/events"
	"mping/internal/logx"
	"mping/internal/recommend"
	"mping/internal/scanner"
	"mping/internal/store"
)

type Service struct {
	cfg     *config.Config
	store   *store.Store
	scanner *scanner.Scanner
	gen     *recommend.Generator
	log     *logx.Logger
	events  *events.Hub

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func New(cfg *config.Config, st *store.Store, sc *scanner.Scanner, gen *recommend.Generator,
	log *logx.Logger, hub *events.Hub) *Service {
	return &Service{cfg: cfg, store: st, scanner: sc, gen: gen, log: log, events: hub, stop: make(chan struct{})}
}

func (s *Service) changed() {
	if s.events != nil {
		s.events.Notify()
	}
}

func (s *Service) Start() {
	s.wg.Add(2)
	go s.scanLoop()
	go s.dailyLoop()
	s.log.Info("后台服务已启动 (自动扫描=%v, 自动生成=%v)", s.cfg.AutoScan, s.cfg.AutoGenerate)
}

func (s *Service) Stop() {
	s.stopOnce.Do(func() { close(s.stop) })
	s.wg.Wait()
}

func (s *Service) ScanNow() error {
	err := s.scanner.Scan()
	if err == nil {
		s.changed()
	}
	return err
}

// GenerateNow replaces today's playlist. It is the tray/admin fallback.
func (s *Service) GenerateNow() (int, error) {
	n, err := s.gen.Regenerate(time.Now())
	if err != nil {
		s.log.Warn("重新生成今日推荐失败: %v", err)
		return 0, err
	}
	s.changed()
	return n, nil
}

// EnsureToday creates today's playlist if it is still missing.
func (s *Service) EnsureToday() {
	if !s.cfg.AutoGenerate {
		return
	}
	created, err := s.gen.EnsureToday(time.Now())
	if err != nil {
		s.log.Warn("检查今日推荐失败: %v", err)
		return
	}
	if created {
		s.changed()
	}
}

func (s *Service) scanLoop() {
	defer s.wg.Done()
	// First configuration may happen after launch, so wait briefly and retry.
	select {
	case <-time.After(2 * time.Second):
	case <-s.stop:
		return
	}
	if s.cfg.AutoScan {
		if err := s.scanner.Scan(); err != nil {
			s.log.Info("首次扫描稍后重试: %v", err)
		} else {
			s.changed()
		}
		s.EnsureToday()
	}
	interval := time.Duration(s.cfg.ScanIntervalS) * time.Second
	if interval < 30*time.Second {
		interval = 30 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			if !s.cfg.AutoScan {
				continue
			}
			if err := s.scanner.Scan(); err != nil {
				s.log.Warn("定时扫描失败: %v", err)
				continue
			}
			s.changed()
			s.EnsureToday()
		}
	}
}

// dailyLoop rolls the playlist over shortly after midnight (and catches up
// after sleep) without needing a configured generation time.
func (s *Service) dailyLoop() {
	defer s.wg.Done()
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.EnsureToday()
		}
	}
}
