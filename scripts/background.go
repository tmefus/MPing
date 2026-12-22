// Unattended PC behaviour: periodic scans and the daily playlist job.
package main

import "time"

func (s *Server) Start() {
	s.wg.Add(2)
	go s.scanLoop()
	go s.dailyLoop()
	s.log.Info("后台服务已启动 (自动扫描=%v, 自动生成=%v)", s.cfg.AutoScan, s.cfg.AutoGenerate)
}

func (s *Server) Stop() {
	s.stopOnce.Do(func() { close(s.stop) })
	s.wg.Wait()
}

func (s *Server) ScanNow() error {
	err := s.scanner.Scan()
	if err == nil {
		s.changed()
	}
	return err
}

// GenerateNow replaces today's playlist. It is the tray/admin fallback.
func (s *Server) GenerateNow() (int, error) {
	n, err := s.gen.Regenerate(time.Now())
	if err != nil {
		s.log.Warn("重新生成今日推荐失败: %v", err)
		return 0, err
	}
	s.changed()
	return n, nil
}

// EnsureToday creates today's playlist if it is still missing.
func (s *Server) EnsureToday() {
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

func (s *Server) scanLoop() {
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
func (s *Server) dailyLoop() {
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
