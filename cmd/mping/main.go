// MPing PC service: a quiet background server that owns the library and
// produces one small daily playlist per listener.
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync/atomic"

	"mping/internal/config"
	"mping/internal/demo"
	"mping/internal/events"
	"mping/internal/logx"
	"mping/internal/recommend"
	"mping/internal/scanner"
	"mping/internal/server"
	"mping/internal/service"
	"mping/internal/store"
	"mping/internal/tray"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "demo" {
		runDemo(os.Args[2:])
		return
	}
	runServer()
}

func runDemo(args []string) {
	fs := flag.NewFlagSet("demo", flag.ExitOnError)
	def := config.Default()
	dir := fs.String("dir", filepath.Join(filepath.Dir(def.DataDir), "demo-music"), "测试曲库目录")
	count := fs.Int("count", 300, "生成的文件数量")
	_ = fs.Parse(args)
	n, err := demo.Generate(*dir, *count)
	if err != nil {
		fmt.Fprintln(os.Stderr, "生成失败:", err)
		os.Exit(1)
	}
	fmt.Printf("已生成 %d 个测试音乐文件：%s（每个约 30KB）\n", n, *dir)
}

func runServer() {
	exeDir := exePath()
	defaultCfg := filepath.Join(exeDir, "mping.json")
	fs := flag.NewFlagSet("mping", flag.ExitOnError)
	cfgPath := fs.String("config", defaultCfg, "配置文件路径")
	library := fs.String("library", "", "曲库目录（首次配置）")
	addr := fs.String("addr", "", "监听地址，如 :9876")
	noTray := fs.Bool("no-tray", false, "不启动托盘（无桌面/调试时使用）")
	once := fs.Bool("once", false, "只做一次扫描与生成后退出")
	_ = fs.Parse(os.Args[1:])

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取配置失败:", err)
		os.Exit(1)
	}
	if *library != "" {
		cfg.LibraryDir = filepath.Clean(*library)
	}
	if *addr != "" {
		cfg.ListenAddr = *addr
	}
	if cfg.LibraryDir == "" {
		cfg.LibraryDir = filepath.Join(exeDir, "music")
		_ = os.MkdirAll(cfg.LibraryDir, 0o755)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "创建数据目录失败:", err)
		os.Exit(1)
	}
	if err := cfg.Save(*cfgPath); err != nil {
		fmt.Fprintln(os.Stderr, "保存配置失败:", err)
		os.Exit(1)
	}
	server.SetConfigPathFn(func(*config.Config) string { return *cfgPath })

	log := logx.New()
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		fmt.Fprintln(os.Stderr, "打开数据库失败:", err)
		os.Exit(1)
	}
	defer st.Close()

	hub := events.New()
	sc := scanner.New(cfg.LibraryDir, st, log)
	gen := recommend.New(st, &cfg, log)
	svc := service.New(&cfg, st, sc, gen, log, hub)
	srv := server.New(&cfg, st, sc, gen, svc, log, hub)

	log.Info("曲库目录: %s", cfg.LibraryDir)
	log.Info("数据文件: %s", cfg.DBPath())

	if *once {
		if err := sc.Scan(); err != nil {
			log.Error("扫描失败: %v", err)
		}
		svc.GenerateNow()
		return
	}

	if err := srv.Listen(); err != nil {
		log.Error("服务监听失败: %v", err)
		fmt.Fprintln(os.Stderr, "服务监听失败:", err)
		os.Exit(1)
	}
	fatal := make(chan struct{}, 1)
	go func() {
		if err := srv.Serve(); err != nil && err != http.ErrServerClosed {
			log.Error("服务运行失败: %v", err)
			fatal <- struct{}{}
		}
	}()
	svc.Start()

	addrs := srv.Addresses()
	fmt.Println("MPing 电脑端已启动")
	fmt.Println("本机管理页:", addrs[0])
	for _, a := range addrs[1:] {
		fmt.Println("手机连接地址:", a)
	}
	fmt.Println("托盘菜单可打开管理页；日常无需操作。")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	stop := make(chan struct{})
	var failed atomic.Bool
	go func() {
		select {
		case <-sig:
		case <-fatal:
			failed.Store(true)
		}
		close(stop)
	}()

	if cfg.Tray && !*noTray && runtime.GOOS == "windows" {
		tray.Run(tray.Callbacks{
			Address:    primary(addrs),
			Open:       func() { openURL(addrs[0]) },
			Regenerate: func() { svc.GenerateNow() },
			Scan: func() {
				if err := svc.ScanNow(); err == nil {
					svc.EnsureToday()
				}
			},
			Stop: stop,
		})
	} else {
		<-stop
	}

	svc.Stop()
	_ = srv.Shutdown()
	log.Info("服务已停止")
	if failed.Load() {
		os.Exit(1)
	}
}

func primary(addrs []string) string {
	if len(addrs) > 1 {
		return addrs[1]
	}
	return addrs[0]
}

func openURL(url string) {
	switch runtime.GOOS {
	case "windows":
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		_ = exec.Command("open", url).Start()
	default:
		_ = exec.Command("xdg-open", url).Start()
	}
}

func exePath() string {
	p, err := os.Executable()
	if err != nil || p == "" {
		p, _ = os.Getwd()
	}
	return filepath.Dir(p)
}
