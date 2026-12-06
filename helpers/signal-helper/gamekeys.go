package main

import (
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Game hotkey block: while a game runs, key combinations from the config (for example
// Raycast's Dictation hotkey Ctrl+Shift+D) are swallowed by a low-level keyboard hook,
// so they don't pop up a launcher over the game. Raycast offers no setting for this.
//
// The hook only exists while a game runs and is installed fresh at every game start:
// Windows calls the most recently installed hook first, so it runs before any hook
// Raycast may have installed earlier, and before RegisterHotKey hotkeys.

var (
	procSetWindowsHookExW   = user32h.NewProc("SetWindowsHookExW")
	procUnhookWindowsHookEx = user32h.NewProc("UnhookWindowsHookEx")
	procCallNextHookEx      = user32h.NewProc("CallNextHookEx")
	procGetMessageW         = user32h.NewProc("GetMessageW")
	procPostThreadMessageW  = user32h.NewProc("PostThreadMessageW")
	procGetAsyncKeyState    = user32h.NewProc("GetAsyncKeyState")
	gameKeyCallback         = windows.NewCallback(onGameKey)
	gameKeysActive          *GameKeys // the hook callback has no context argument
)

const (
	whKeyboardLL  = 13
	wmQuit        = 0x0012
	wmKeyDown     = 0x0100
	wmKeyUp       = 0x0101
	wmSysKeyDown  = 0x0104
	wmSysKeyUp    = 0x0105
	llkhfInjected = 0x10
	modCtrl       = 1
	modShift      = 2
	modAlt        = 4
	modWin        = 8
)

type kbdLLHook struct {
	Vk, Scan, Flags, Time uint32
	ExtraInfo             uintptr
}

type hookMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	X, Y    int32
	_       uint32
}

type combo struct {
	mods uint8
	vk   uint32
	text string
}

type GameKeysStatus struct {
	Active  bool       `json:"active"`
	Combos  []string   `json:"combos"`
	Blocked int        `json:"blocked"`
	LastAt  *time.Time `json:"lastAt,omitempty"`
}

type GameKeys struct {
	app       *App
	mu        sync.Mutex
	combos    []combo
	swallowed map[uint32]bool // keys whose key-down was eaten: eat the key-up too
	thread    uint32          // hook thread, 0 while no hook is installed
	st        GameKeysStatus
}

func newGameKeys(app *App) *GameKeys {
	return &GameKeys{app: app, swallowed: map[uint32]bool{}}
}

func (g *GameKeys) Status() GameKeysStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.st
	st.Combos = []string{}
	for _, c := range g.combos {
		st.Combos = append(st.Combos, c.text)
	}
	return st
}

func (g *GameKeys) Start() {
	go func() {
		for {
			g.sync()
			time.Sleep(2 * time.Second)
		}
	}()
}

func (g *GameKeys) sync() {
	combos := parseCombos(g.app.Config().GameMode.BlockHotkeys)
	running, game := g.app.keyboard.GameRunning()
	g.mu.Lock()
	g.combos = combos
	installed := g.thread != 0
	g.mu.Unlock()
	want := running && len(combos) > 0
	switch {
	case want && !installed:
		g.install(game)
	case !want && installed:
		g.uninstall()
	}
}

func (g *GameKeys) install(game string) {
	ready := make(chan uint32)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		h, _, err := procSetWindowsHookExW.Call(whKeyboardLL, gameKeyCallback, 0, 0)
		if h == 0 {
			logf("game keys: SetWindowsHookEx failed: %v", err)
			ready <- 0
			return
		}
		ready <- windows.GetCurrentThreadId()
		var m hookMsg
		for {
			r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(r) <= 0 {
				break
			}
		}
		procUnhookWindowsHookEx.Call(h)
	}()
	id := <-ready
	if id == 0 {
		return
	}
	g.mu.Lock()
	g.thread, g.st.Active = id, true
	gameKeysActive = g
	texts := []string{}
	for _, c := range g.combos {
		texts = append(texts, c.text)
	}
	g.mu.Unlock()
	logf("game keys: %q runs, blocking %s", game, strings.Join(texts, ", "))
}

func (g *GameKeys) uninstall() {
	g.mu.Lock()
	id := g.thread
	g.thread, g.st.Active = 0, false
	g.swallowed = map[uint32]bool{}
	g.mu.Unlock()
	procPostThreadMessageW.Call(uintptr(id), wmQuit, 0, 0)
	logf("game keys: game ended, hotkeys free again")
}

func onGameKey(code int, wParam uintptr, k *kbdLLHook) uintptr {
	if g := gameKeysActive; g != nil && code >= 0 && k.Flags&llkhfInjected == 0 && g.handle(k.Vk, uint32(wParam)) {
		return 1
	}
	r, _, _ := procCallNextHookEx.Call(0, uintptr(code), wParam, uintptr(unsafe.Pointer(k)))
	return r
}

// handle returns true when the event is swallowed. It runs inside the hook and must be quick.
func (g *GameKeys) handle(vk, message uint32) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch message {
	case wmKeyDown, wmSysKeyDown:
		mods := currentMods()
		for _, c := range g.combos {
			if c.vk == vk && c.mods == mods {
				if !g.swallowed[vk] { // count a held key once
					now := time.Now()
					g.st.Blocked++
					g.st.LastAt = &now
					go logf("game keys: blocked %s", c.text)
				}
				g.swallowed[vk] = true
				return true
			}
		}
		return g.swallowed[vk] // auto-repeat after the modifiers were let go
	case wmKeyUp, wmSysKeyUp:
		if g.swallowed[vk] {
			delete(g.swallowed, vk)
			return true
		}
	}
	return false
}

func keyDown(vk uintptr) bool {
	state, _, _ := procGetAsyncKeyState.Call(vk)
	return state&0x8000 != 0
}

func currentMods() uint8 {
	var m uint8
	if keyDown(0x11) { // VK_CONTROL
		m |= modCtrl
	}
	if keyDown(0x10) { // VK_SHIFT
		m |= modShift
	}
	if keyDown(0x12) { // VK_MENU
		m |= modAlt
	}
	if keyDown(0x5B) || keyDown(0x5C) { // VK_LWIN, VK_RWIN
		m |= modWin
	}
	return m
}

// parseCombos reads entries like "Ctrl+Shift+D", "Strg+Alt+F5" or "Win+H"; a combination
// needs at least one modifier, so a plain letter can never be blocked by mistake.
func parseCombos(list []string) []combo {
	var out []combo
	for _, text := range list {
		var c combo
		ok := true
		for _, part := range strings.Split(strings.ToLower(strings.TrimSpace(text)), "+") {
			part = strings.TrimSpace(part)
			switch part {
			case "ctrl", "strg", "control":
				c.mods |= modCtrl
			case "shift", "umschalt":
				c.mods |= modShift
			case "alt":
				c.mods |= modAlt
			case "win", "windows":
				c.mods |= modWin
			default:
				if c.vk != 0 {
					ok = false
				}
				c.vk = keyCode(part)
				if c.vk == 0 {
					ok = false
				}
			}
		}
		if !ok || c.vk == 0 || c.mods == 0 {
			if strings.TrimSpace(text) != "" {
				logf("game keys: %q is not a key combination like Ctrl+Shift+D, ignored", text)
			}
			continue
		}
		c.text = strings.TrimSpace(text)
		out = append(out, c)
	}
	return out
}

func keyCode(key string) uint32 {
	if len(key) == 1 && (key[0] >= 'a' && key[0] <= 'z' || key[0] >= '0' && key[0] <= '9') {
		return uint32(strings.ToUpper(key)[0])
	}
	if len(key) >= 2 && key[0] == 'f' {
		if n, err := strconv.Atoi(key[1:]); err == nil && n >= 1 && n <= 24 {
			return uint32(0x70 + n - 1)
		}
	}
	switch key {
	case "space", "leertaste":
		return 0x20
	case "enter", "return":
		return 0x0D
	case "tab":
		return 0x09
	case "esc", "escape":
		return 0x1B
	}
	return 0
}
