// Command bridge 把 kbcore 解码逻辑编成 iOS 静态库（c-archive），
// 供原生 Swift 键盘扩展调用。nsgo 键盘运行时在真机 appex 里起不来
// （诊断版/三变体全不出界面），iOS 壳改原生 Swift，Go 只管解码。
//
// 接口约定：每个导出函数返回一段 JSON（C 字符串，调用方 t9_free 释放）：
//
//	{"ready":bool,"err":"...","digits":"5462","candidates":["经常",...],
//	 "composing":bool,"gen":3,
//	 "actions":[{"type":"insert","text":"经常"},
//	            {"type":"marked","text":"经常"},
//	            {"type":"delete","count":1},
//	            {"type":"next"},{"type":"dismiss"}]}
//
// actions 是本次调用里 kbcore 经 Host 发出的上屏动作，Swift 侧按序
// 应用到 textDocumentProxy。所有调用在 Swift 侧串行化（主队列），
// t9_init 例外：可在后台队列调用加载引擎，加载期间其他调用返回
// ready=false，Swift 侧排队重放按键。
package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"encoding/json"
	"runtime/debug"
	"sync"
	"unsafe"

	"t9ime/internal/kbcore"
)

func init() {
	// 键盘扩展内存上限只有几十 MB：软上限+勤 GC，宁可多回收
	// 也别被 jetsam 杀掉切回英文键盘。
	debug.SetMemoryLimit(40 << 20)
	debug.SetGCPercent(50)
}

type action struct {
	Type  string `json:"type"`
	Text  string `json:"text,omitempty"`
	Count int    `json:"count,omitempty"`
}

// host 收集 kbcore 的上屏动作，随本次调用的 JSON 一并返回。
type host struct {
	mu      sync.Mutex
	actions []action
}

func (h *host) add(a action) {
	h.mu.Lock()
	h.actions = append(h.actions, a)
	h.mu.Unlock()
}
func (h *host) InsertText(text string) { h.add(action{Type: "insert", Text: text}) }
func (h *host) DeleteBackward(count int) {
	h.add(action{Type: "delete", Count: count})
}
func (h *host) SetMarkedText(text string, _, _ int) {
	h.add(action{Type: "marked", Text: text})
}
func (h *host) NextInputMode() { h.add(action{Type: "next"}) }
func (h *host) Dismiss()       { h.add(action{Type: "dismiss"}) }
func (h *host) drain() []action {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.actions
	h.actions = nil
	return out
}

var (
	h    = &host{}
	ctrl = kbcore.NewController(h, nil, nil)
	gen  int // 最近一次按键代次，RefreshFull 防抖用
)

type reply struct {
	Ready      bool     `json:"ready"`
	Err        string   `json:"err,omitempty"`
	Digits     string   `json:"digits"`
	Candidates []string `json:"candidates"`
	Composing  bool     `json:"composing"`
	Gen        int      `json:"gen"`
	Actions    []action `json:"actions"`
}

func encode() *C.char {
	st := ctrl.State()
	r := reply{
		Ready:      st.Ready,
		Err:        st.Err,
		Digits:     st.Digits,
		Candidates: st.Candidates,
		Composing:  st.Composing,
		Gen:        gen,
		Actions:    h.drain(),
	}
	if r.Candidates == nil {
		r.Candidates = []string{}
	}
	if r.Actions == nil {
		r.Actions = []action{}
	}
	b, err := json.Marshal(r)
	if err != nil {
		b = []byte(`{"ready":false,"err":"json 编码失败","digits":"","candidates":[],"composing":false,"gen":0,"actions":[]}`)
	}
	return C.CString(string(b))
}

//export t9_free
func t9_free(p *C.char) { C.free(unsafe.Pointer(p)) }

//export t9_init
func t9_init(lexPath, modelPath *C.char) *C.char {
	eng, err := kbcore.LoadEnginePaths(C.GoString(lexPath), C.GoString(modelPath))
	ctrl.SetEngine(eng, err)
	return encode()
}

//export t9_state
func t9_state() *C.char { return encode() }

//export t9_press_digit
func t9_press_digit(d C.int) *C.char {
	gen = ctrl.PressDigit(byte(d))
	return encode()
}

//export t9_refresh_full
func t9_refresh_full(g C.int) *C.char {
	ctrl.RefreshFull(context.Background(), int(g))
	return encode()
}

//export t9_backspace
func t9_backspace() *C.char {
	ctrl.Backspace()
	return encode()
}

//export t9_backspace_all
func t9_backspace_all() *C.char {
	ctrl.BackspaceAll()
	return encode()
}

//export t9_choose
func t9_choose(i C.int, whole C.int) *C.char {
	if whole != 0 {
		ctrl.ChooseWhole(int(i))
	} else {
		ctrl.Choose(int(i))
	}
	return encode()
}

//export t9_space
func t9_space() *C.char {
	ctrl.Space()
	return encode()
}

//export t9_enter
func t9_enter() *C.char {
	ctrl.Enter()
	return encode()
}

//export t9_insert_symbol
func t9_insert_symbol(s *C.char) *C.char {
	ctrl.InsertSymbol(C.GoString(s))
	return encode()
}

//export t9_sync_context
func t9_sync_context(before *C.char) *C.char {
	ctrl.SyncContext(C.GoString(before))
	return encode()
}

//export t9_commit_composition
func t9_commit_composition() *C.char {
	ctrl.CommitComposition()
	return encode()
}

//export t9_reset
func t9_reset() *C.char {
	ctrl.Reset()
	return encode()
}

func main() {}
