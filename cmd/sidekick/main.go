//go:build windows

// Command sidekick runs a standalone Windows overlay chat UI backed by Pi RPC
// with a Krono-inspired monochrome Direct3D 11 MyGo interface.
package main

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/yudopr11/pi-gamer-sidekick/assets"
	"github.com/yudopr11/pi-gamer-sidekick/internal/chat"
	"github.com/yudopr11/pi-gamer-sidekick/internal/config"
	"github.com/yudopr11/pi-gamer-sidekick/internal/discovery"
	"github.com/yudopr11/pi-gamer-sidekick/internal/rpc"
)

const appVersion = "v0.2.0"

var (
	dwmapiDLL                 = syscall.NewLazyDLL("dwmapi.dll")
	procDwmSetWindowAttribute = dwmapiDLL.NewProc("DwmSetWindowAttribute")
	user32DLL                 = syscall.NewLazyDLL("user32.dll")
	procSetWindowPos          = user32DLL.NewProc("SetWindowPos")
)

func callWin32(proc *syscall.LazyProc, args ...uintptr) {
	r1, r2, err := proc.Call(args...)
	_, _, _ = r1, r2, err
}

func disableWindowShadow(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	const (
		dwmwaNCRenderingPolicy      = 2
		dwmncrpDisabled             = 1
		dwmwaWindowCornerPreference = 33
		dwmwcpDoNotRound            = 1
	)
	policy := int32(dwmncrpDisabled)
	callWin32(procDwmSetWindowAttribute, hwnd, dwmwaNCRenderingPolicy, uintptr(unsafe.Pointer(&policy)), unsafe.Sizeof(policy))
	corner := int32(dwmwcpDoNotRound)
	callWin32(procDwmSetWindowAttribute, hwnd, dwmwaWindowCornerPreference, uintptr(unsafe.Pointer(&corner)), unsafe.Sizeof(corner))
}

func applyTopMostWin32(hwnd uintptr, top bool) {
	if hwnd == 0 {
		return
	}
	const (
		hwndTopmost       = ^uintptr(0) // -1
		hwndNotopmost     = ^uintptr(1) // -2
		swpNoSize         = 0x0001
		swpNoMove         = 0x0002
		swpNoActivate     = 0x0010
		swpAsyncWindowPos = 0x4000
		flags             = swpNoMove | swpNoSize | swpNoActivate | swpAsyncWindowPos
	)
	insertAfter := hwndNotopmost
	if top {
		insertAfter = hwndTopmost
	}
	callWin32(procSetWindowPos, hwnd, insertAfter, 0, 0, 0, 0, flags)
}

func resolveRepoRoot() string {
	candidates := []string{}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, wd)
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Dir(exe))
	}
	for _, dir := range candidates {
		if info, err := os.Stat(filepath.Join(dir, "extensions", "index.ts")); err == nil && !info.IsDir() {
			return dir
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return "."
}

type sidekickApp struct {
	win        *mygo.Window
	repoRoot   string
	configPath string
	extPath    string
	agentDir   string

	cfg         config.Config
	catalog     discovery.Catalog
	sessionsMu  sync.RWMutex
	sessions    []discovery.SessionSummary
	store       *chat.Store
	cachedSnap  chat.Snapshot
	cachedRev   uint64
	lastMsgRev  uint64
	scroll      ui.ScrollState
	cfgScroll   ui.ScrollState
	panelScroll ui.ScrollState

	draft               string
	activePanel         string // "", "cfg", "sessions", "models"
	cfgTab              string // "ext", "tools", "skills", "mcp", "ui"
	thinkDropdownOpen   bool
	renamingSessionPath string
	renameDraft         string
	cfgDirty            bool
	glassSlider         float64
	mdOpts              markdown.Options
	mdThemeValid        bool
	mdTransparent       bool
	mdGlassAlpha        float32

	rpcLifecycleMu sync.Mutex
	rpcMu          sync.Mutex
	rpcGen         atomic.Uint64
	client         *rpc.Client
	ctx            context.Context
	cancel         context.CancelFunc

	initOnce   sync.Once
	invalidate func()
}

func newSidekickApp() *sidekickApp {
	appCtx, appCancel := context.WithCancel(context.TODO())
	root := resolveRepoRoot()
	extPath := filepath.Join(root, "extensions", "index.ts")
	if info, err := os.Stat(extPath); err != nil || info.IsDir() {
		extPath = ""
	}
	agentDir := discovery.DefaultAgentDir()
	cat, err := discovery.Discover(agentDir, filepath.Join(root, "skills"))
	if err != nil {
		log.Printf("discovery warning: %v", err)
	}

	cfgPath := filepath.Join(root, "sidekick-ui.json")
	cfg, existed, err := config.Load(cfgPath)
	if err != nil {
		log.Printf("config load warning: %v", err)
	}
	if !existed {
		cfg.Selection = discovery.DefaultSelection(cat)
	} else if len(cfg.Selection.Extensions) == 0 && len(cat.Extensions) > 0 {
		cfg.Selection.Extensions = discovery.DefaultSelection(cat).Extensions
	}

	return &sidekickApp{
		repoRoot:    root,
		configPath:  cfgPath,
		extPath:     extPath,
		agentDir:    agentDir,
		cfg:         cfg,
		catalog:     cat,
		store:       chat.NewStore(),
		cfgTab:      "ext",
		glassSlider: float64(cfg.GlassAlpha) * 100.0,
		ctx:         appCtx,
		cancel:      appCancel,
	}
}

func (a *sidekickApp) saveConfig() {
	if err := config.Save(a.configPath, a.cfg); err != nil {
		a.store.AddSystemMessage("config save failed: " + err.Error())
	}
}

func (a *sidekickApp) refreshCatalog() {
	cat, err := discovery.Discover(a.agentDir, filepath.Join(a.repoRoot, "skills"))
	if err != nil {
		a.store.AddSystemMessage("discovery error: " + err.Error())
		return
	}
	a.catalog = cat
	if a.invalidate != nil {
		a.invalidate()
	}
}

func (a *sidekickApp) buildLaunchArgs() []string {
	return discovery.BuildRPCArgs(a.catalog, a.cfg.Selection, discovery.LaunchOptions{
		ExtensionPath: a.extPath,
		NoSession:     false,
	})
}

func (a *sidekickApp) startPiWithArgs(args []string) {
	a.rpcLifecycleMu.Lock()
	defer a.rpcLifecycleMu.Unlock()

	gen := a.rpcGen.Add(1)

	a.rpcMu.Lock()
	old := a.client
	a.client = nil
	a.rpcMu.Unlock()

	if old != nil {
		if err := old.Close(); err != nil {
			log.Printf("rpc close warning: %v", err)
		}
	}

	a.store.SetConnected(false)
	client, err := rpc.StartProcess(args, a.repoRoot, func(ev rpc.Event) {
		if a.rpcGen.Load() != gen {
			return
		}
		a.store.ApplyEvent(ev)
	})
	if err != nil {
		if a.rpcGen.Load() == gen {
			a.store.AddSystemMessage("failed to start pi: " + err.Error())
		}
		return
	}

	a.rpcMu.Lock()
	a.client = client
	a.rpcMu.Unlock()

	a.store.SetConnected(true)
	go a.syncPiMeta(client, gen)
}

func (a *sidekickApp) syncPiMeta(c *rpc.Client, gen uint64) {
	if c == nil || (gen != 0 && a.rpcGen.Load() != gen) {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()

	if st, err := c.GetState(ctx); err == nil && (gen == 0 || a.rpcGen.Load() == gen) {
		a.store.SetSessionMeta(st.Model, st.ThinkingLevel, st.SessionFile)
	}
	if models, err := c.GetAvailableModels(ctx); err == nil && (gen == 0 || a.rpcGen.Load() == gen) {
		a.store.SetModels(models)
	}
	if levels, err := c.GetAvailableThinkingLevels(ctx); err == nil && (gen == 0 || a.rpcGen.Load() == gen) {
		a.store.SetThinkingLevels(levels)
	}
}

func (a *sidekickApp) refreshSessions() {
	list := discovery.DiscoverSessions(a.agentDir, a.repoRoot)
	a.sessionsMu.Lock()
	a.sessions = list
	a.sessionsMu.Unlock()
	if a.invalidate != nil {
		a.invalidate()
	}
}

func (a *sidekickApp) getSessions() []discovery.SessionSummary {
	a.sessionsMu.RLock()
	defer a.sessionsMu.RUnlock()
	return a.sessions
}

func (a *sidekickApp) selectSession(sess discovery.SessionSummary) {
	c := a.currentClient()
	if c == nil {
		a.store.AddSystemMessage("pi is not connected")
		return
	}
	a.activePanel = ""
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		cancelled, err := c.SwitchSession(ctx, sess.FilePath)
		if err != nil {
			a.store.AddSystemMessage("switch session error: " + err.Error())
			return
		}
		if cancelled {
			a.store.AddSystemMessage("session switch cancelled")
			return
		}
		msgs, err := c.GetMessages(ctx)
		if err != nil {
			a.store.AddSystemMessage("load messages error: " + err.Error())
		} else {
			a.store.ReplaceMessages(msgs)
		}
		a.syncPiMeta(c, 0)
	}()
}

func (a *sidekickApp) renameSession(sess discovery.SessionSummary, newName string, activeSessionFile string) {
	name := strings.TrimSpace(newName)
	if name == "" {
		return
	}
	a.renamingSessionPath = ""
	a.renameDraft = ""

	isActive := activeSessionFile != "" && strings.EqualFold(filepath.Clean(sess.FilePath), filepath.Clean(activeSessionFile))
	if isActive {
		c := a.currentClient()
		if c != nil {
			go func() {
				ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
				defer cancel()
				if err := c.SetSessionName(ctx, name); err != nil {
					a.store.AddSystemMessage("rename session error: " + err.Error())
					return
				}
				a.syncPiMeta(c, 0)
				a.refreshSessions()
			}()
			return
		}
	}

	if err := discovery.RenameSessionFile(sess.FilePath, name); err != nil {
		a.store.AddSystemMessage("rename session error: " + err.Error())
		return
	}
	a.refreshSessions()
}

func (a *sidekickApp) selectModel(m rpc.ModelInfo) {
	c := a.currentClient()
	if c == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if model, err := c.SetModel(ctx, m.Provider, m.ID); err != nil {
			a.store.AddSystemMessage("set model error: " + err.Error())
			return
		} else {
			_ = model
		}
		a.syncPiMeta(c, 0)
	}()
}

func (a *sidekickApp) selectThinkingLevel(level string) {
	c := a.currentClient()
	if c == nil {
		return
	}
	a.thinkDropdownOpen = false
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if err := c.SetThinkingLevel(ctx, level); err != nil {
			a.store.AddSystemMessage("set thinking error: " + err.Error())
			return
		}
		a.syncPiMeta(c, 0)
	}()
}

func shortThinkingLabel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "":
		return "—"
	case "minimal":
		return "MIN"
	case "medium":
		return "MED"
	default:
		return strings.ToUpper(level)
	}
}

func (a *sidekickApp) stopPi() {
	a.rpcLifecycleMu.Lock()
	defer a.rpcLifecycleMu.Unlock()

	a.rpcGen.Add(1)
	a.rpcMu.Lock()
	c := a.client
	a.client = nil
	a.rpcMu.Unlock()
	if c != nil {
		if err := c.Close(); err != nil {
			log.Printf("rpc close warning: %v", err)
		}
	}
	if a.cancel != nil {
		a.cancel()
	}
}

func (a *sidekickApp) currentClient() *rpc.Client {
	a.rpcMu.Lock()
	defer a.rpcMu.Unlock()
	return a.client
}

func (a *sidekickApp) sendPrompt(text string) {
	msg := strings.TrimSpace(text)
	if msg == "" {
		return
	}
	if chat.IsSlashCommand(msg) {
		a.store.AddSystemMessage("slash commands are disabled in chat — use the toolbar buttons")
		return
	}
	c := a.currentClient()
	if c == nil {
		a.store.AddSystemMessage("pi is not connected")
		return
	}
	a.thinkDropdownOpen = false
	a.store.AddUserMessage(msg)
	behavior := ""
	if a.cachedSnap.Streaming {
		behavior = "steer"
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		if disp, err := c.Prompt(ctx, msg, behavior); err != nil {
			a.store.AddSystemMessage("prompt error: " + err.Error())
		} else {
			_ = disp
		}
	}()
}

// sendInternalCommand invokes a Pi slash command triggered by a UI button (e.g. BIND -> /gs play).
func (a *sidekickApp) sendInternalCommand(cmd string) {
	c := a.currentClient()
	if c == nil {
		a.store.AddSystemMessage("pi is not connected")
		return
	}
	a.thinkDropdownOpen = false
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		if disp, err := c.Prompt(ctx, cmd, ""); err != nil {
			a.store.AddSystemMessage("command error: " + err.Error())
		} else {
			_ = disp
		}
	}()
}

func (a *sidekickApp) abortRun() {
	c := a.currentClient()
	if c == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
		defer cancel()
		if err := c.Abort(ctx); err != nil {
			a.store.AddSystemMessage("abort error: " + err.Error())
		}
	}()
}

func (a *sidekickApp) newSession() {
	c := a.currentClient()
	a.store.ClearMessages()
	if c == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
		defer cancel()
		if err := c.NewSession(ctx); err != nil {
			a.store.AddSystemMessage("new session error: " + err.Error())
			return
		}
		a.syncPiMeta(c, 0)
	}()
}

func (a *sidekickApp) respondUISelect(id, value string) {
	c := a.currentClient()
	a.store.ClearPendingUI()
	if c == nil {
		return
	}
	go func() {
		if err := c.RespondUIValue(id, value); err != nil {
			a.store.AddSystemMessage("ui response error: " + err.Error())
		}
	}()
}

func (a *sidekickApp) respondUIConfirm(id string, ok bool) {
	c := a.currentClient()
	a.store.ClearPendingUI()
	if c == nil {
		return
	}
	go func() {
		if err := c.RespondUIConfirm(id, ok); err != nil {
			a.store.AddSystemMessage("ui confirm error: " + err.Error())
		}
	}()
}

func (a *sidekickApp) respondUICancel(id string) {
	c := a.currentClient()
	a.store.ClearPendingUI()
	if c == nil {
		return
	}
	go func() {
		if err := c.RespondUICancel(id); err != nil {
			a.store.AddSystemMessage("ui cancel error: " + err.Error())
		}
	}()
}

func (a *sidekickApp) applyTopMost() {
	if a.win == nil {
		return
	}
	a.win.SetAlwaysOnTop(a.cfg.AlwaysOnTop)
	applyTopMostWin32(a.win.NativeHandle(), a.cfg.AlwaysOnTop)
}

func (a *sidekickApp) setTopMost(v bool) {
	a.cfg.AlwaysOnTop = v
	a.applyTopMost()
	a.saveConfig()
}

func (a *sidekickApp) setTransparent(v bool) {
	a.cfg.Transparent = v
	a.saveConfig()
}

// --- Shared Krono primitives -------------------------------------------------

func flatBtnStyled(c *ui.Context, p chat.Palette, label string, accent ui.Color, active bool, idleFg ui.Color) bool {
	btn := ui.ButtonBase(c).Radius(0).Padding(4, 8)
	bg := p.Card
	border := p.Border
	fg := idleFg
	if active {
		bg = p.Surface
		border = accent
		fg = p.Fg
	} else if btn.Hovered() {
		bg = p.Hover
		border = p.Muted
		fg = p.Fg
	}
	return btn.Background(bg).Border(1, border).Children(func() {
		ui.Text(c, label).FontSize(10).Font("Cascadia Mono").Bold().TextColor(fg)
	}).Clicked()
}

func flatBtn(c *ui.Context, p chat.Palette, label string) bool {
	return flatBtnStyled(c, p, label, p.Border, false, p.Soft)
}

func flatBtnAccent(c *ui.Context, p chat.Palette, label string, accent ui.Color, active bool) bool {
	return flatBtnStyled(c, p, label, accent, active, p.Muted)
}

func segTabBtn(c *ui.Context, p chat.Palette, label string, active bool) bool {
	btn := ui.ButtonBase(c).Grow(1).Radius(0).Padding(5, 6).Center()
	bg := p.Bg
	border := p.Border
	fg := p.Muted
	if active {
		bg = p.Surface
		border = p.Fg
		fg = p.Fg
	} else if btn.Hovered() {
		bg = p.Hover
		border = p.Muted
		fg = p.Soft
	}
	return btn.Background(bg).Border(1, border).Children(func() {
		ui.Text(c, label).FontSize(9).Font("Cascadia Mono").Bold().TextColor(fg)
	}).Clicked()
}

func segToggle(c *ui.Context, p chat.Palette, on bool) (bool, bool) {
	clicked := false
	next := on
	ui.Row(c).Gap(2).Children(func() {
		if flatBtnAccent(c, p, "ON", p.Green, on) && !on {
			next = true
			clicked = true
		}
		if flatBtnAccent(c, p, "OFF", p.Fg, !on) && on {
			next = false
			clicked = true
		}
	})
	return next, clicked
}

func winCtrlBtn(c *ui.Context, p chat.Palette, label string, size float32, danger bool) bool {
	btn := ui.ButtonBase(c).Width(size).Height(size).Radius(0).Center()
	bg := p.Bg
	border := p.Border
	fg := p.Muted
	if btn.Hovered() {
		if danger {
			bg = p.Red
			border = p.Red
			fg = p.Fg
		} else {
			bg = p.Hover
			border = p.Muted
			fg = p.Fg
		}
	}
	return btn.Background(bg).Border(1, border).Children(func() {
		ui.Text(c, label).FontSize(11).Font("Cascadia Mono").TextColor(fg)
	}).Clicked()
}

func toggleRow(c *ui.Context, p chat.Palette, name, desc string, on bool) bool {
	btn := ui.ButtonBase(c).FillWidth().Radius(0).Padding(6, 9)
	bg := p.Bg
	border := p.Border
	badge := "OFF"
	badgeCol := p.Muted
	if on {
		bg = p.Surface
		border = p.Green
		badge = "ON"
		badgeCol = p.Green
	} else if btn.Hovered() {
		bg = p.Hover
		border = p.Muted
	}
	return btn.Background(bg).Border(1, border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
			ui.Column(c).Grow(1).Gap(2).Children(func() {
				ui.Text(c, name).FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Fg)
				if desc != "" {
					ui.Text(c, desc).FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
				}
			})
			ui.Text(c, badge).FontSize(9).Font("Cascadia Mono").Bold().TextColor(badgeCol)
		})
	}).Clicked()
}

func starterActionRow(c *ui.Context, p chat.Palette, title, hint string, accent ui.Color) bool {
	btn := ui.ButtonBase(c).FillWidth().Radius(0).Padding(8, 10)
	bg := p.Bg
	border := p.Border
	if btn.Hovered() {
		bg = p.Hover
		border = accent
	}
	return btn.Background(bg).BorderWidth(1, 1, 1, 2).BorderColor(border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
			ui.Column(c).Grow(1).Gap(2).Children(func() {
				ui.Text(c, title).FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Fg)
				ui.Text(c, hint).FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
			})
			ui.Text(c, "→").FontSize(11).Font("Cascadia Mono").TextColor(accent)
		})
	}).Clicked()
}

// --- Root view ---------------------------------------------------------------

func (a *sidekickApp) view(c *ui.Context) {
	a.initOnce.Do(func() {
		a.invalidate = c.Invalidate
		a.store.SetOnChange(c.Invalidate)
		if a.win != nil {
			hwnd := a.win.NativeHandle()
			disableWindowShadow(hwnd)
			a.applyTopMost()
		}
		args := a.buildLaunchArgs()
		go a.startPiWithArgs(args)
	})

	// Clear the root canvas so Windows DirectComposition shows the game behind
	// the window whenever GLASS (translucent) mode is active.
	c.Root().Background(ui.Transparent)

	// Zero-allocation snapshot cache: only copy slices when Store revision advances.
	if rev := a.store.Revision(); rev != a.cachedRev {
		a.cachedSnap = a.store.Snapshot()
		a.cachedRev = rev
	}
	snap := a.cachedSnap
	p := chat.PaletteFor(a.cfg.Transparent, a.cfg.GlassAlpha)
	a.syncMarkdownTheme(p)

	// Auto-scroll chat only on message changes and only when already near bottom.
	if snap.MessageRev != a.lastMsgRev {
		atBottom := a.scroll.MaxY <= 0 || a.scroll.Y >= a.scroll.MaxY-32
		a.lastMsgRev = snap.MessageRev
		if atBottom {
			a.scroll.Y = math.MaxFloat32
		}
	}

	ui.Column(c).Fill().Background(p.Bg).Border(1, p.Border).Children(func() {
		a.viewHeader(c, p, snap)
		a.viewStatusStrip(c, p, snap)
		switch a.activePanel {
		case "cfg":
			a.viewConfigPanel(c, p)
		case "sessions":
			a.viewSessionsPanel(c, p, snap)
		case "models":
			a.viewModelsPanel(c, p, snap)
		default:
			if a.thinkDropdownOpen {
				a.viewThinkingDropdown(c, p, snap)
			}
			a.viewChatBody(c, p, snap)
			if snap.PendingUI != nil {
				a.viewPendingPicker(c, p, snap.PendingUI)
			}
			a.viewComposer(c, p, snap)
		}
	})
}

func (a *sidekickApp) syncMarkdownTheme(p chat.Palette) {
	if a.mdThemeValid && a.mdTransparent == a.cfg.Transparent && a.mdGlassAlpha == a.cfg.GlassAlpha {
		return
	}
	a.mdThemeValid = true
	a.mdTransparent = a.cfg.Transparent
	a.mdGlassAlpha = a.cfg.GlassAlpha
	a.mdOpts.Theme = &markdown.Theme{
		FontSize:            12,
		CodeFont:            "Cascadia Mono",
		LineHeight:          1.45,
		CodeLineHeight:      1.35,
		Text:                p.Fg,
		Strong:              p.Fg,
		Muted:               p.Muted,
		Link:                p.Blue,
		Code:                p.Fg,
		CodeBackground:      p.Surface,
		CodeSize:            0.88,
		BlockSpacing:        0.55,
		ItemSpacing:         0.20,
		QuoteBar:            p.Blue,
		QuoteText:           p.Soft,
		QuoteBarWidth:       2,
		Rule:                p.Border,
		CodeBlockBackground: p.Bg,
		CodeBlockBorder:     p.Border,
		CodeBlockRadius:     0,
		CodeBlockPadding:    0.65,
		TableBorder:         p.Border,
		TableHeader:         p.Surface,
		TableStripe:         p.Bg,
		Checkbox:            p.Green,
	}
}

func (a *sidekickApp) viewHeader(c *ui.Context, p chat.Palette, snap chat.Snapshot) {
	dot := p.Red
	if snap.Connected {
		dot = p.Green
		if snap.Streaming {
			dot = p.Amber
		}
	}

	ui.Row(c).FillWidth().Height(40).Padding(0, 8, 0, 12).AlignItems(ui.Center).Gap(5).
		BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Row(c).Grow(1).FillHeight().AlignItems(ui.Center).Gap(7).DragWindow().Children(func() {
			ui.Box(c).Width(7).Height(7).Background(dot).Radius(0)
			ui.Text(c, "SIDEKICK").FontSize(12).Font("Cascadia Mono").Bold().TextColor(p.Fg)
			ui.Text(c, "/").FontSize(11).Font("Cascadia Mono").TextColor(p.Border)
			ui.Text(c, appVersion).FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
		})

		if flatBtnAccent(c, p, "TOP", p.Green, a.cfg.AlwaysOnTop) {
			a.setTopMost(!a.cfg.AlwaysOnTop)
		}
		if flatBtnAccent(c, p, "GLASS", p.Blue, a.cfg.Transparent) {
			a.setTransparent(!a.cfg.Transparent)
		}
		cfgAccent := p.Fg
		if a.cfgDirty {
			cfgAccent = p.Amber
		}
		if flatBtnAccent(c, p, "CFG", cfgAccent, a.activePanel == "cfg" || a.cfgDirty) {
			a.thinkDropdownOpen = false
			if a.activePanel == "cfg" {
				a.activePanel = ""
			} else {
				a.activePanel = "cfg"
			}
		}

		ui.Box(c).Width(1).Height(16).Background(p.Border)
		ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
			if winCtrlBtn(c, p, "–", 24, false) && a.win != nil {
				a.win.Minimize()
			}
			if winCtrlBtn(c, p, "×", 24, true) && a.win != nil {
				go a.stopPi()
				a.win.Close()
			}
		})
	})
}

func (a *sidekickApp) viewStatusStrip(c *ui.Context, p chat.Palette, snap chat.Snapshot) {
	rail := p.Border
	status := snap.SidekickStatus
	switch {
	case !snap.Connected:
		rail = p.Red
		status = "× Pi offline"
	case snap.ActiveTool != "":
		rail = p.Amber
		status = "▸ running " + snap.ActiveTool + "…"
	case snap.Streaming:
		rail = p.Amber
		if status == "" {
			status = "● Pi responding…"
		}
	case status != "":
		if strings.HasPrefix(status, "●") {
			rail = p.Green
		}
		status = strings.Replace(status, "Sidekick ", "", 1)
		if before, after, ok := strings.Cut(status, " · "); ok {
			_ = after
			status = before
		}
	default:
		status = "○ Ready"
	}

	modelLabel := snap.Model.DisplayLabel()
	if modelLabel == "" {
		modelLabel = "model"
	}
	thinkArrow := "v"
	if a.thinkDropdownOpen {
		thinkArrow = "^"
	}
	thinkLabel := shortThinkingLabel(snap.ThinkingLevel) + " " + thinkArrow

	ui.Column(c).FillWidth().Background(p.Card).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Box(c).FillWidth().Height(2).Background(rail)
		ui.Row(c).FillWidth().Padding(5, 8).AlignItems(ui.Center).Gap(5).Children(func() {
			ui.Row(c).Grow(1).AlignItems(ui.Center).Children(func() {
				ui.Text(c, chat.TruncateLabel(status, 14)).FontSize(9).Font("Cascadia Mono").TextColor(p.Soft)
			})
			ui.Row(c).AlignItems(ui.Center).Gap(3).Children(func() {
				if flatBtnAccent(c, p, chat.TruncateLabel(modelLabel, 13)+" v", p.Fg, a.activePanel == "models") {
					a.thinkDropdownOpen = false
					if a.activePanel == "models" {
						a.activePanel = ""
					} else {
						a.activePanel = "models"
					}
				}
				if flatBtnAccent(c, p, thinkLabel, p.Blue, a.thinkDropdownOpen || (snap.ThinkingLevel != "" && snap.ThinkingLevel != "off")) {
					a.activePanel = ""
					a.thinkDropdownOpen = !a.thinkDropdownOpen
				}
			})
			ui.Box(c).Width(1).Height(16).Background(p.Border)
			ui.Row(c).AlignItems(ui.Center).Gap(3).Children(func() {
				if flatBtn(c, p, "BIND") {
					a.activePanel = ""
					a.thinkDropdownOpen = false
					a.sendInternalCommand("/gs play")
				}
				if flatBtnAccent(c, p, "SESS", p.Fg, a.activePanel == "sessions") {
					a.thinkDropdownOpen = false
					a.renamingSessionPath = ""
					if a.activePanel == "sessions" {
						a.activePanel = ""
					} else {
						a.refreshSessions()
						a.activePanel = "sessions"
					}
				}
				if flatBtn(c, p, "NEW") {
					a.activePanel = ""
					a.thinkDropdownOpen = false
					a.newSession()
				}
			})
		})
	})
}

func (a *sidekickApp) viewChatBody(c *ui.Context, p chat.Palette, snap chat.Snapshot) {
	ui.Scroll(c).Grow(1).FillWidth().TrackScroll(&a.scroll).Children(func() {
		ui.Column(c).FillWidth().Padding(10, 10).Gap(8).Children(func() {
			if len(snap.Messages) == 0 {
				a.viewEmptyState(c, p)
				return
			}
			for _, m := range snap.Messages {
				a.viewMessage(c, p, m)
			}
		})
	})
}

func (a *sidekickApp) viewEmptyState(c *ui.Context, p chat.Palette) {
	ui.Column(c).FillWidth().Padding(12, 12).Gap(10).Background(p.Card).Border(1, p.Border).Children(func() {
		ui.Column(c).FillWidth().Gap(3).Children(func() {
			ui.Text(c, "PI GAMER SIDEKICK").FontSize(11).Font("Cascadia Mono").Bold().TextColor(p.Fg)
			ui.Text(c, "Game-aware Pi overlay. Pin with TOP, see behind with GLASS.").FontSize(10).TextColor(p.Muted)
		})
		ui.Column(c).FillWidth().Gap(5).Children(func() {
			if starterActionRow(c, p, "BIND GAME WINDOW", "Pick a window for on-demand screenshots (/gs play)", p.Green) {
				a.sendInternalCommand("/gs play")
			}
			if starterActionRow(c, p, "RESUME SESSION", "Continue a previous Pi conversation", p.Blue) {
				a.refreshSessions()
				a.activePanel = "sessions"
			}
			if starterActionRow(c, p, "CONFIGURE PI", "Toggle extensions, tools, skills, MCP & glass opacity", p.Fg) {
				a.activePanel = "cfg"
			}
		})
	})
}

func (a *sidekickApp) viewMessage(c *ui.Context, p chat.Palette, m chat.Message) {
	switch m.Role {
	case chat.RoleUser:
		ui.Row(c).FillWidth().Padding(0, 0, 0, 22).Children(func() {
			ui.Column(c).FillWidth().Padding(8, 10).Gap(3).Background(p.Surface).
				BorderWidth(1, 1, 1, 2).BorderColor(p.Blue).Children(func() {
				ui.Text(c, "YOU").FontSize(9).Font("Cascadia Mono").Bold().TextColor(p.Blue)
				ui.Text(c, m.Text).FontSize(12).TextColor(p.Fg)
			})
		})
	case chat.RoleAssistant:
		label := "PI"
		accent := p.Border
		labelCol := p.Muted
		if m.Streaming {
			label = "PI · STREAMING"
			accent = p.Green
			labelCol = p.Green
		}
		ui.Column(c).FillWidth().Padding(9, 11).Gap(4).Background(p.Card).
			BorderWidth(1, 1, 1, 2).BorderColor(accent).Children(func() {
			ui.Text(c, label).FontSize(9).Font("Cascadia Mono").Bold().TextColor(labelCol)
			if m.Streaming {
				markdown.Stream(c, m.Text, &a.mdOpts).FillWidth()
			} else {
				markdown.View(c, m.Text, &a.mdOpts).FillWidth()
			}
		})
	case chat.RoleTool:
		ui.Row(c).FillWidth().Padding(3, 8).Background(p.Card).Border(1, p.Border).Children(func() {
			ui.Text(c, "▸ "+m.Text).FontSize(9).Font("Cascadia Mono").TextColor(p.Amber)
		})
	default:
		ui.Row(c).FillWidth().Padding(2, 6).Children(func() {
			ui.Text(c, "— "+m.Text).FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
		})
	}
}

func (a *sidekickApp) viewPendingPicker(c *ui.Context, p chat.Palette, req *rpc.ExtensionUIRequest) {
	title := req.Title
	if title == "" {
		title = "SELECT"
	}
	ui.Column(c).FillWidth().Padding(9, 10).Gap(6).Background(p.Surface).
		BorderWidth(2, 0, 0, 0).BorderColor(p.Amber).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Text(c, strings.ToUpper(title)).FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Amber)
			if flatBtn(c, p, "CANCEL") {
				a.respondUICancel(req.ID)
			}
		})
		if req.Method == "confirm" {
			if req.Message != "" {
				ui.Text(c, req.Message).FontSize(11).TextColor(p.Soft)
			}
			ui.Row(c).Gap(6).Children(func() {
				if flatBtnAccent(c, p, "YES", p.Green, true) {
					a.respondUIConfirm(req.ID, true)
				}
				if flatBtn(c, p, "NO") {
					a.respondUIConfirm(req.ID, false)
				}
			})
			return
		}
		for _, opt := range req.Options {
			option := opt
			btn := ui.ButtonBase(c).FillWidth().Radius(0).Padding(6, 9)
			bg := p.Card
			border := p.Border
			if btn.Hovered() {
				bg = p.Hover
				border = p.Fg
			}
			if btn.Background(bg).Border(1, border).Children(func() {
				ui.Text(c, option).FontSize(10).Font("Cascadia Mono").TextColor(p.Fg)
			}).Clicked() {
				a.respondUISelect(req.ID, option)
			}
		}
	})
}

func (a *sidekickApp) viewThinkingDropdown(c *ui.Context, p chat.Palette, snap chat.Snapshot) {
	ui.Row(c).FillWidth().Justify(ui.End).Padding(4, 10, 0, 10).Children(func() {
		ui.Column(c).Width(156).Background(p.Surface).Border(1, p.Border).Padding(4, 4).Gap(2).Children(func() {
			ui.Text(c, "THINKING LEVEL").FontSize(8).Font("Cascadia Mono").Bold().TextColor(p.Muted)
			if len(snap.ThinkingLevels) == 0 {
				ui.Text(c, "not supported").FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
				return
			}
			for _, l := range snap.ThinkingLevels {
				lvl := l
				active := lvl == snap.ThinkingLevel
				btn := ui.ButtonBase(c).FillWidth().Radius(0).Padding(5, 8)
				bg := p.Bg
				border := p.Border
				fg := p.Soft
				if active {
					bg = p.Card
					border = p.Blue
					fg = p.Fg
				} else if btn.Hovered() {
					bg = p.Hover
					border = p.Muted
					fg = p.Fg
				}
				if btn.Background(bg).Border(1, border).Children(func() {
					ui.Row(c).FillWidth().Justify(ui.SpaceBetween).AlignItems(ui.Center).Children(func() {
						ui.Text(c, strings.ToUpper(lvl)).FontSize(9).Font("Cascadia Mono").Bold().TextColor(fg)
						if active {
							ui.Text(c, "●").FontSize(9).Font("Cascadia Mono").TextColor(p.Blue)
						}
					})
				}).Clicked() {
					a.selectThinkingLevel(lvl)
				}
			}
		})
	})
}

func (a *sidekickApp) viewSessionsPanel(c *ui.Context, p chat.Palette, snap chat.Snapshot) {
	sessions := a.getSessions()
	ui.Column(c).Grow(1).FillWidth().Children(func() {
		ui.Scroll(c).Grow(1).FillWidth().TrackScroll(&a.panelScroll).Children(func() {
			ui.Column(c).FillWidth().Padding(10, 12).Gap(8).Children(func() {
				ui.Text(c, fmt.Sprintf("PREVIOUS SESSIONS (%d)", len(sessions))).FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Soft)
				if len(sessions) == 0 {
					ui.Text(c, "No previous sessions found for this folder.").FontSize(10).Font("Cascadia Mono").TextColor(p.Muted)
				}
				for _, s := range sessions {
					sess := s
					active := strings.EqualFold(filepath.Clean(sess.FilePath), filepath.Clean(snap.SessionFile)) && snap.SessionFile != ""
					sub := sess.UpdatedAt.Local().Format("Jan 02 15:04")
					isRenaming := a.renamingSessionPath == sess.FilePath

					ui.Column(c).FillWidth().Gap(4).Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).Children(func() {
							ui.Column(c).Grow(1).Children(func() {
								if toggleRow(c, p, sess.Title, sub, active) {
									a.renamingSessionPath = ""
									a.selectSession(sess)
								}
							})
							if flatBtnAccent(c, p, "REN", p.Amber, isRenaming) {
								if isRenaming {
									a.renamingSessionPath = ""
								} else {
									a.renamingSessionPath = sess.FilePath
									a.renameDraft = sess.Title
								}
							}
						})
						if isRenaming {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).Padding(4, 6).Background(p.Card).Border(1, p.Amber).Children(func() {
								in := ui.TextInput(c, &a.renameDraft).
									Placeholder("Session name…").
									Grow(1).
									Radius(0).
									Background(p.Bg).
									Border(1, p.Border).
									Font("Cascadia Mono").
									TextColor(p.Fg)
								if in.Submitted() || flatBtnAccent(c, p, "SAVE", p.Green, strings.TrimSpace(a.renameDraft) != "") {
									a.renameSession(sess, a.renameDraft, snap.SessionFile)
								}
								if flatBtn(c, p, "×") {
									a.renamingSessionPath = ""
								}
							})
						}
					})
				}
			})
		})

		panelFooter(c, p, a.refreshSessions, func() {
			a.renamingSessionPath = ""
			a.activePanel = ""
		})
	})
}

func panelFooter(c *ui.Context, p chat.Palette, onRefresh, onBack func()) {
	ui.Row(c).FillWidth().Padding(8, 10).AlignItems(ui.Center).Justify(ui.SpaceBetween).Background(p.Card).
		BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		if flatBtn(c, p, "REFRESH") {
			onRefresh()
		}
		if flatBtn(c, p, "BACK") {
			onBack()
		}
	})
}

func (a *sidekickApp) viewModelsPanel(c *ui.Context, p chat.Palette, snap chat.Snapshot) {
	ui.Column(c).Grow(1).FillWidth().Children(func() {
		ui.Scroll(c).Grow(1).FillWidth().TrackScroll(&a.panelScroll).Children(func() {
			ui.Column(c).FillWidth().Padding(10, 12).Gap(10).Children(func() {
				ui.Column(c).FillWidth().Gap(6).Padding(8, 10).Background(p.Card).Border(1, p.Border).Children(func() {
					ui.Text(c, fmt.Sprintf("MODELS (%d)", len(snap.AvailableModels))).FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Soft)
					if len(snap.AvailableModels) == 0 {
						ui.Text(c, "No models available yet").FontSize(10).Font("Cascadia Mono").TextColor(p.Muted)
					}
					for _, m := range snap.AvailableModels {
						model := m
						active := model.Provider == snap.Model.Provider && model.ID == snap.Model.ID
						if toggleRow(c, p, model.DisplayLabel(), model.Provider+"/"+model.ID, active) {
							a.selectModel(model)
							a.activePanel = ""
						}
					}
				})
			})
		})

		panelFooter(c, p, func() {
			go a.syncPiMeta(a.currentClient(), 0)
		}, func() {
			a.activePanel = ""
		})
	})
}

func (a *sidekickApp) viewComposer(c *ui.Context, p chat.Palette, snap chat.Snapshot) {
	ui.Row(c).FillWidth().Padding(8, 10).AlignItems(ui.Center).Gap(6).Background(p.Card).
		BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		in := ui.TextInput(c, &a.draft).
			Placeholder("Ask Pi… (Enter to send)").
			Grow(1).
			Radius(0).
			Background(p.Bg).
			Border(1, p.Border).
			Font("Cascadia Mono").
			TextColor(p.Fg)

		if snap.Streaming {
			if flatBtnAccent(c, p, "STOP", p.Red, true) {
				a.abortRun()
			}
		} else {
			if in.Submitted() || flatBtnAccent(c, p, "SEND", p.Fg, strings.TrimSpace(a.draft) != "") {
				text := a.draft
				a.draft = ""
				a.sendPrompt(text)
			}
		}
	})
}

func (a *sidekickApp) viewConfigPanel(c *ui.Context, p chat.Palette) {
	ui.Column(c).Grow(1).FillWidth().Children(func() {
		// Segmented CFG tab bar.
		ui.Row(c).FillWidth().Padding(8, 10, 0, 10).Gap(3).Children(func() {
			if segTabBtn(c, p, "EXT", a.cfgTab == "ext") {
				a.cfgTab = "ext"
			}
			if segTabBtn(c, p, "TOOLS", a.cfgTab == "tools") {
				a.cfgTab = "tools"
			}
			if segTabBtn(c, p, "SKILLS", a.cfgTab == "skills") {
				a.cfgTab = "skills"
			}
			if segTabBtn(c, p, "MCP", a.cfgTab == "mcp") {
				a.cfgTab = "mcp"
			}
			if segTabBtn(c, p, "UI", a.cfgTab == "ui") {
				a.cfgTab = "ui"
			}
		})

		ui.Scroll(c).Grow(1).FillWidth().TrackScroll(&a.cfgScroll).Children(func() {
			ui.Column(c).FillWidth().Padding(10, 10).Gap(8).Children(func() {
				switch a.cfgTab {
				case "ext":
					a.viewCfgExtensions(c, p)
				case "tools":
					a.viewCfgTools(c, p)
				case "skills":
					a.viewCfgSkills(c, p)
				case "mcp":
					a.viewCfgMCP(c, p)
				default:
					a.viewCfgUI(c, p)
				}
			})
		})

		// Sticky footer actions.
		ui.Row(c).FillWidth().Padding(8, 10).AlignItems(ui.Center).Justify(ui.SpaceBetween).Background(p.Card).
			BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
				if flatBtn(c, p, "REFRESH") {
					a.refreshCatalog()
				}
				if a.cfgDirty {
					ui.Text(c, "UNSAVED").FontSize(9).Font("Cascadia Mono").Bold().TextColor(p.Amber)
				}
			})
			ui.Row(c).Gap(6).Children(func() {
				if flatBtn(c, p, "BACK") {
					a.activePanel = ""
				}
				if flatBtnAccent(c, p, "APPLY & RESTART", p.Green, a.cfgDirty) {
					a.cfgDirty = false
					a.activePanel = ""
					a.saveConfig()
					args := a.buildLaunchArgs()
					go a.startPiWithArgs(args)
				}
			})
		})
	})
}

func (a *sidekickApp) viewCfgExtensions(c *ui.Context, p chat.Palette) {
	enabled := 0
	for _, ex := range a.catalog.Extensions {
		if a.cfg.Selection.Extensions[ex.Name] {
			enabled++
		}
	}
	ui.Row(c).FillWidth().Justify(ui.SpaceBetween).Children(func() {
		ui.Text(c, "PI EXTENSIONS").FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Soft)
		ui.Text(c, fmt.Sprintf("%d / %d ON", enabled, len(a.catalog.Extensions))).FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
	})
	if len(a.catalog.Extensions) == 0 {
		ui.Text(c, "No extensions found in ~/.pi/agent").FontSize(10).Font("Cascadia Mono").TextColor(p.Muted)
		return
	}
	for _, ex := range a.catalog.Extensions {
		ext := ex
		on := a.cfg.Selection.Extensions[ext.Name]
		sub := ext.Source
		if ext.Description != "" {
			sub = ext.Source + " · " + ext.Description
		}
		if toggleRow(c, p, ext.Name, sub, on) {
			a.cfg.Selection.Extensions[ext.Name] = !on
			a.cfgDirty = true
		}
	}
}

func (a *sidekickApp) viewCfgTools(c *ui.Context, p chat.Palette) {
	enabled := 0
	for _, t := range a.catalog.Tools {
		if a.cfg.Selection.Tools[t.Name] {
			enabled++
		}
	}
	ui.Row(c).FillWidth().Justify(ui.SpaceBetween).Children(func() {
		ui.Text(c, "PI BUILT-IN TOOLS").FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Soft)
		ui.Text(c, fmt.Sprintf("%d / %d ON", enabled, len(a.catalog.Tools))).FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
	})
	for _, t := range a.catalog.Tools {
		tool := t
		on := a.cfg.Selection.Tools[tool.Name]
		if toggleRow(c, p, tool.Name, tool.Description, on) {
			a.cfg.Selection.Tools[tool.Name] = !on
			a.cfgDirty = true
		}
	}
}

func (a *sidekickApp) viewCfgSkills(c *ui.Context, p chat.Palette) {
	enabled := 0
	for _, sk := range a.catalog.Skills {
		if a.cfg.Selection.Skills[sk.Name] {
			enabled++
		}
	}
	ui.Row(c).FillWidth().Justify(ui.SpaceBetween).Children(func() {
		ui.Text(c, "PI SKILLS").FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Soft)
		ui.Text(c, fmt.Sprintf("%d / %d ON", enabled, len(a.catalog.Skills))).FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
	})
	if len(a.catalog.Skills) == 0 {
		ui.Text(c, "No skills found in ~/.pi/agent/skills").FontSize(10).Font("Cascadia Mono").TextColor(p.Muted)
		return
	}
	for _, sk := range a.catalog.Skills {
		skill := sk
		on := a.cfg.Selection.Skills[skill.Name]
		if toggleRow(c, p, skill.Name, skill.Description, on) {
			a.cfg.Selection.Skills[skill.Name] = !on
			a.cfgDirty = true
		}
	}
}

func (a *sidekickApp) viewCfgMCP(c *ui.Context, p chat.Palette) {
	enabled := 0
	for _, srv := range a.catalog.MCPServers {
		if a.cfg.Selection.MCPServers[srv.Name] {
			enabled++
		}
	}
	ui.Row(c).FillWidth().Justify(ui.SpaceBetween).Children(func() {
		ui.Text(c, "PI MCP SERVERS").FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Soft)
		ui.Text(c, fmt.Sprintf("%d / %d ON", enabled, len(a.catalog.MCPServers))).FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
	})
	if len(a.catalog.MCPServers) == 0 {
		ui.Text(c, "No servers found in ~/.pi/agent/mcp.json").FontSize(10).Font("Cascadia Mono").TextColor(p.Muted)
		return
	}
	for _, srv := range a.catalog.MCPServers {
		server := srv
		on := a.cfg.Selection.MCPServers[server.Name]
		sub := server.Transport
		if server.Description != "" {
			sub = server.Transport + " · " + server.Description
		}
		if toggleRow(c, p, server.Name, sub, on) {
			a.cfg.Selection.MCPServers[server.Name] = !on
			a.cfgDirty = true
		}
	}
}

func (a *sidekickApp) viewCfgUI(c *ui.Context, p chat.Palette) {
	ui.Column(c).FillWidth().Gap(8).Padding(10, 10).Background(p.Card).Border(1, p.Border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				ui.Text(c, "ALWAYS ON TOP").FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Fg)
				ui.Text(c, "Keep overlay pinned above game").FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
			})
			if next, changed := segToggle(c, p, a.cfg.AlwaysOnTop); changed {
				a.setTopMost(next)
			}
		})
	})

	ui.Column(c).FillWidth().Gap(8).Padding(10, 10).Background(p.Card).Border(1, p.Border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				ui.Text(c, "GLASS OVERLAY").FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Fg)
				ui.Text(c, "See game behind chat surfaces").FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
			})
			if next, changed := segToggle(c, p, a.cfg.Transparent); changed {
				a.setTransparent(next)
			}
		})
		ui.Row(c).FillWidth().Justify(ui.SpaceBetween).Padding(4, 0, 0, 0).Children(func() {
			ui.Text(c, "GLASS OPACITY").FontSize(9).Font("Cascadia Mono").TextColor(p.Muted)
			ui.Text(c, fmt.Sprintf("%.0f%%", a.glassSlider)).FontSize(10).Font("Cascadia Mono").Bold().TextColor(p.Fg)
		})
		if ui.Slider(c, &a.glassSlider, 20, 95).Step(5).FillWidth().Changed() {
			a.cfg.GlassAlpha = float32(a.glassSlider / 100.0)
			a.saveConfig()
		}
	})
}

func main() {
	a := newSidekickApp()

	mygo.App.WhenReady(func() {
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:         "pi-sidekick " + appVersion,
			Frameless:     true,
			DisableShadow: true,
			Transparent:   true,
			AlwaysOnTop:   a.cfg.AlwaysOnTop,
			Width:         a.cfg.Width,
			Height:        a.cfg.Height,
			MinWidth:      config.MinWidth,
			MinHeight:     config.MinHeight,
			Content:       ui.View(a.view),
		})
		if err := a.win.SetIcon(assets.IconPNG); err != nil {
			log.Printf("set window icon failed: %v", err)
		}
	})

	if err := mygo.App.Run(); err != nil {
		log.Printf("app exited with error: %v", err)
		a.stopPi()
		os.Exit(1)
	}
	a.stopPi()
}
