package main

import (
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestNavBarReservesRightTitleBarInset(t *testing.T) {
	orig := useCustomWindowControls
	useCustomWindowControls = func() bool { return false }
	t.Cleanup(func() { useCustomWindowControls = orig })

	a := newTestUIApp(t)
	tt := ui.NewTester(func(c *ui.Context) {
		c.SetTheme(a.theme)
		ui.Box(c).Fill().Children(func() {
			a.navBar(c, 0)
		})
	}, 1280, 820)
	const rightControlsWidth = 138
	tt.SetTitleBar(ui.TitleBar{Height: navHeight, Right: rightControlsWidth})
	tt.Frame()

	gearRect, ok := tt.Find("设置")
	if !ok {
		t.Fatal("settings button missing")
	}
	if gearRect.X+gearRect.W > 1280-rightControlsWidth {
		t.Fatalf("settings button overlaps right titlebar controls: gear=%+v rightStart=%d", gearRect, 1280-rightControlsWidth)
	}
	if _, ok := tt.Find("最小化"); ok {
		t.Fatal("custom window controls should not render when disabled")
	}
}

func TestNavBarWindowsCustomControlsLayoutAndActions(t *testing.T) {
	orig := useCustomWindowControls
	useCustomWindowControls = func() bool { return true }
	t.Cleanup(func() { useCustomWindowControls = orig })

	a := newTestUIApp(t)
	var maximized, fullScreen bool
	var minClicks, maxClicks, closeClicks int
	a.winCtl = &windowControls{
		isMaximized:    func() bool { return maximized },
		isFullScreen:   func() bool { return fullScreen },
		minimize:       func() { minClicks++ },
		toggleMaximize: func() { maxClicks++; maximized = !maximized },
		close:          func() { closeClicks++ },
	}

	tt := ui.NewTester(func(c *ui.Context) {
		c.SetTheme(a.theme)
		ui.Box(c).Fill().Children(func() {
			a.navBar(c, 0)
		})
	}, 900, 600)
	tt.Frame()

	gearRect, ok := tt.Find("设置")
	if !ok {
		t.Fatal("settings button missing")
	}
	minRect, ok := tt.Find("最小化")
	if !ok {
		t.Fatal("minimize button missing")
	}
	maxRect, ok := tt.Find("最大化")
	if !ok {
		t.Fatal("maximize button missing")
	}
	closeRect, ok := tt.Find("关闭窗口")
	if !ok {
		t.Fatal("close button missing")
	}

	if gearRect.X+gearRect.W >= minRect.X {
		t.Fatalf("settings button overlaps minimize button: gear=%+v min=%+v", gearRect, minRect)
	}
	if !(minRect.X+minRect.W <= maxRect.X && maxRect.X+maxRect.W <= closeRect.X) {
		t.Fatalf("window control buttons overlap or out of order: min=%+v max=%+v close=%+v", minRect, maxRect, closeRect)
	}
	if closeRect.X+closeRect.W != 900 || closeRect.Y != 0 || closeRect.H != navHeight {
		t.Fatalf("close button should sit flush at top-right: got %+v", closeRect)
	}

	if err := tt.Click("最小化"); err != nil {
		t.Fatalf("click minimize: %v", err)
	}
	if err := tt.Click("最大化"); err != nil {
		t.Fatalf("click maximize: %v", err)
	}
	tt.Frame()
	if minClicks != 1 || maxClicks != 1 || !maximized {
		t.Fatalf("unexpected clicks/state: min=%d max=%d maximized=%v", minClicks, maxClicks, maximized)
	}
	if _, ok := tt.Find("还原"); !ok {
		t.Fatal("restore button label should show while maximized")
	}

	if err := tt.Click("关闭窗口"); err != nil {
		t.Fatalf("click close: %v", err)
	}
	if closeClicks != 1 {
		t.Fatalf("expected 1 close click, got %d", closeClicks)
	}

	// Fullscreen hides custom window controls.
	fullScreen = true
	tt.Frame()
	if _, ok := tt.Find("最小化"); ok {
		t.Fatal("window controls should hide in fullscreen")
	}
	if _, ok := tt.Find("关闭窗口"); ok {
		t.Fatal("close button should hide in fullscreen")
	}
}
