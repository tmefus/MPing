//go:build windows

package main

import (
	"github.com/getlantern/systray"
)

// Run blocks until the user quits from the tray. The HTTP service and the
// scheduler run on their own goroutines in the meantime.
func Run(cb Callbacks) {
	systray.Run(func() { onReady(cb) }, func() {
		if cb.Exit != nil {
			cb.Exit()
		}
	})
}

func onReady(cb Callbacks) {
	systray.SetIcon(Icon())
	systray.SetTitle("MPing")
	systray.SetTooltip("MPing · 每日音乐推荐 · " + cb.Address)

	mOpen := systray.AddMenuItem("打开管理页", "查看连接地址与诊断")
	mRegen := systray.AddMenuItem("立即重新生成", "兜底操作，日常无需使用")
	mScan := systray.AddMenuItem("重新扫描曲库", "扫描新增或变化的音乐文件")
	systray.AddSeparator()
	mQuit := systray.AddMenuItem("退出", "停止后台服务")

	if cb.Stop != nil {
		go func() {
			<-cb.Stop
			systray.Quit()
		}()
	}
	go func() {
		for {
			select {
			case <-mOpen.ClickedCh:
				if cb.Open != nil {
					cb.Open()
				}
			case <-mRegen.ClickedCh:
				if cb.Regenerate != nil {
					cb.Regenerate()
				}
			case <-mScan.ClickedCh:
				if cb.Scan != nil {
					cb.Scan()
				}
			case <-mQuit.ClickedCh:
				systray.Quit()
				return
			}
		}
	}()
}
