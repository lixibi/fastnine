// Command keyboard 是九宫格拼音键盘扩展入口（nsgo RunKeyboard）。
// iOS 上跑在 PlugIns/Keyboard.appex 里，Linux 上走 IBus 面板，
// macOS 走 InputMethodKit；界面与逻辑共用 internal/kbcore。
package main

import (
	"context"
	"log"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo"
	"github.com/nsgo-dev/nsgo/base"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/icons/lucide"
	"github.com/nsgo-dev/nsgo/keyboard"

	"t9ime/internal/kbcore"
)

// diagMode 由诊断构建经 -ldflags "-X main.diagMode=1" 注入：
// 诊断版完全不建控制器、不加载词库/模型，只渲染九宫格 UI，
// 用来切分「appex 启动层死」还是「引擎加载死」。
var diagMode string

// versionLabel 显示在候选栏，用户截图即可确认装的是哪一版。
const versionLabel = "v0.1.2"

func main() {
	// 键盘扩展内存上限只有几十 MB：给 Go 堆设软上限+更勤 GC，
	// 宁可多回收也别被系统 jetsam 杀掉切回英文键盘。
	debug.SetMemoryLimit(40 << 20)
	debug.SetGCPercent(50)
	if err := nsgo.RunKeyboard(newIME, keyboard.DefaultHeight(312)); err != nil {
		log.Fatal(err)
	}
}

// 配色：深色中性底，灰青强调只给首选候选一小块。
var (
	colBG     = core.RGB(0x1C1E22)
	colBar    = core.RGB(0x23262C)
	colKey    = core.RGB(0x33373F)
	colKeyAlt = core.RGB(0x282C33)
	colText   = core.RGB(0xE8EAED)
	colMuted  = core.RGB(0x9AA0A6)
	colAccent = core.RGB(0x83A598)
	colOnAcc  = core.RGB(0x14201B)
)

func stateEqual(a, b kbcore.State) bool {
	return a.Ready == b.Ready && a.Err == b.Err && a.Page == b.Page &&
		a.Digits == b.Digits && a.Composing == b.Composing &&
		slices.Equal(a.Candidates, b.Candidates)
}

type ime struct {
	s    *keyboard.Session
	ctrl *kbcore.Controller

	mu       sync.Mutex
	setState func(kbcore.State)
	cancel   context.CancelFunc
	delStop  chan struct{}
}

func newIME(s *keyboard.Session) keyboard.Instance {
	if diagMode == "1" {
		return diagInstance(s)
	}
	m := &ime{s: s}
	m.ctrl = kbcore.NewController(s, nil, nil)
	m.ctrl.OnChange = func(st kbcore.State) {
		s.Post(func() {
			m.mu.Lock()
			set := m.setState
			m.mu.Unlock()
			if set != nil {
				set(st)
			}
		})
	}
	// 引擎异步加载：键盘界面先出来，词库 mmap+模型解析不挡首帧。
	go func() {
		eng, err := kbcore.SharedEngine()
		m.ctrl.SetEngine(eng, err)
	}()

	handler := keyboard.Handler{
		OnActivate: func(s *keyboard.Session) {
			m.ctrl.SyncContext(s.Context().Before)
		},
		OnContextChange: func(s *keyboard.Session) {
			m.ctrl.SyncContext(s.Context().Before)
		},
		OnCommitComposition: func(s *keyboard.Session) { m.ctrl.CommitComposition() },
		OnReset:             func(s *keyboard.Session) { m.ctrl.Reset() },
		OnKey:               m.onHardwareKey,
	}
	return keyboard.Instance{View: m.view, Handler: handler}
}

// scheduleFull 防抖：停顿 280ms 后全量神经重排；期间又按键则取消旧的。
func (m *ime) scheduleFull(gen int) {
	m.mu.Lock()
	if m.cancel != nil {
		m.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.mu.Unlock()
	go func() {
		select {
		case <-time.After(280 * time.Millisecond):
			m.ctrl.RefreshFull(ctx, gen)
		case <-ctx.Done():
		}
	}()
}

func (m *ime) pressDigit(d byte) {
	gen := m.ctrl.PressDigit(d)
	m.scheduleFull(gen)
}

func (m *ime) onHardwareKey(s *keyboard.Session, ev keyboard.KeyEvent) bool {
	if ev.Release || ev.Modifiers.Control || ev.Modifiers.Alt || ev.Modifiers.Platform {
		return false
	}
	switch ev.Key {
	case "backspace":
		if m.ctrl.State().Composing {
			m.ctrl.Backspace()
			return true
		}
		return false
	case "space":
		if m.ctrl.State().Composing {
			m.ctrl.Space()
			return true
		}
		return false
	case "enter":
		if m.ctrl.State().Composing {
			m.ctrl.Enter()
			return true
		}
		return false
	case "escape":
		if m.ctrl.State().Composing {
			m.ctrl.Reset()
			return true
		}
		return false
	}
	if len(ev.Key) == 1 && ev.Key[0] >= '2' && ev.Key[0] <= '9' {
		m.pressDigit(ev.Key[0])
		if s.Mode() == keyboard.ModePanel {
			s.ShowPanel(core.Size{Width: 420, Height: 84})
		}
		return true
	}
	return false
}

func (m *ime) view(cx *core.Scope) core.Node {
	sig := core.NewSignalFunc(cx, m.ctrl.State(), stateEqual)
	m.mu.Lock()
	m.setState = sig.Set
	m.mu.Unlock()

	// 注意：这里绝不能做资源加载。view 会被反复调用，旧版在此每次
	// ReadAsset 读 17MB 并重复建引擎，真机上内存爆掉被系统杀扩展。
	// 引擎只走 newIME 里的 SharedEngine 单飞文件加载（appex 内
	// lexicon.t9lx 与可执行文件同目录，mmap 只读不占堆）。

	if m.s.Mode() == keyboard.ModePanel {
		return m.panelView(sig)
	}
	m.s.SetHeight(312)
	return m.embeddedView(sig)
}

// candidateBar 候选栏：横向滚动，首选高亮，点选逐词上屏，长按整句。
func (m *ime) candidateBar(sig *core.Signal[kbcore.State]) core.Node {
	return core.Scroll{
		Horizontal:    true,
		HideIndicator: true,
		Style: core.Style{
			Height:     core.Pt(44),
			Background: colBar,
		},
		Children: []core.Node{
			core.View{
				Style: core.Style{
					Direction:  core.Row,
					AlignItems: core.AlignCenter,
					Padding:    core.Symmetric(6, 4),
					Gap:        6,
				},
				Children: []core.Node{
					core.Each(
						func() []string { return sig.Get().Candidates },
						func(c string) string { return c },
						func(_ *core.Scope, item func() string, index func() int) core.Node {
							return base.Button{
								Label: item(),
								StyleFunc: func() core.Style {
									bg, fg := colKey, colText
									if index() == 0 {
										bg, fg = colAccent, colOnAcc
									}
									return core.Style{
										Padding:        core.Symmetric(12, 7),
										Background:     bg,
										Color:          fg,
										CornerRadius:   8,
										AlignItems:     core.AlignCenter,
										JustifyContent: core.JustifyCenter,
									}
								},
								Children: []core.Node{
									core.Text{
										ContentFunc: item,
										StyleFunc: func() core.Style {
											fg := colText
											if index() == 0 {
												fg = colOnAcc
											}
											return core.Style{Color: fg, FontSize: 17}
										},
									},
								},
								OnPress:     func(core.PressEvent) { m.ctrl.Choose(index()) },
								OnLongPress: func(core.PressEvent) { m.ctrl.ChooseWhole(index()) },
							}
						}),
					// 无候选时的占位提示
					core.Text{
						ContentFunc: func() string {
							st := sig.Get()
							switch {
							case st.Err != "" && !st.Ready:
								return "词库加载失败：" + st.Err
							case !st.Ready:
								return "加载中…"
							case !st.Composing:
								return "九宫格拼音 " + versionLabel
							default:
								return ""
							}
						},
						Style: core.Style{Color: colMuted, FontSize: 14},
					},
				},
			},
		},
	}
}

func (m *ime) previewRow(sig *core.Signal[kbcore.State]) core.Node {
	return core.View{
		Style: core.Style{
			Direction:  core.Row,
			Height:     core.Pt(20),
			AlignItems: core.AlignCenter,
			Padding:    core.Symmetric(10, 0),
			Background: colBar,
		},
		Children: []core.Node{
			core.Text{
				ContentFunc: func() string { return sig.Get().Preview },
				Style:       core.Style{Color: colMuted, FontSize: 13},
			},
		},
	}
}

// key 一个键：主标签 + 可选副标签（字母），或图标。
type keySpec struct {
	label  string
	sub    string
	icon   *core.SVG
	grow   float32
	height float32
	alt    bool // 功能键底色
	press  func()
	long   func()
}

func (m *ime) keyNode(k keySpec) core.Node {
	bg := colKey
	if k.alt {
		bg = colKeyAlt
	}
	var children []core.Node
	if k.icon != nil {
		children = append(children, core.Icon{
			SVG:   k.icon,
			Label: k.label,
			Style: core.Style{Width: core.Pt(22), Height: core.Pt(22), Color: colText},
		})
	} else {
		children = append(children, core.Text{
			Content: k.label,
			Style:   core.Style{Color: colText, FontSize: 19},
		})
		if k.sub != "" {
			children = append(children, core.Text{
				Content: k.sub,
				Style:   core.Style{Color: colMuted, FontSize: 10},
			})
		}
	}
	grow := k.grow
	if grow == 0 {
		grow = 1
	}
	height := k.height
	if height == 0 {
		height = 52
	}
	btn := base.Button{
		Label: k.label,
		Style: core.Style{
			FlexGrow:       grow,
			Height:         core.Pt(core.Points(height)),
			AlignItems:     core.AlignCenter,
			JustifyContent: core.JustifyCenter,
			Background:     bg,
			CornerRadius:   8,
		},
		Children: children,
		OnPress:  func(core.PressEvent) { k.press() },
	}
	if k.long != nil {
		btn.OnLongPress = func(core.PressEvent) { k.long() }
	}
	return btn
}

func rowNode(keys []core.Node) core.Node {
	return core.View{
		Style:    core.Style{Direction: core.Row, Gap: 6},
		Children: keys,
	}
}

// deleteKey 删除键：点按退一键，长按先清组合串再连删宿主文字。
func (m *ime) deleteKey() core.Node {
	btn := m.keyNode(keySpec{
		label: "删除", icon: lucide.Delete(), alt: true,
		press: func() { m.ctrl.Backspace() },
	}).(base.Button)
	btn.OnLongPress = func(core.PressEvent) {
		m.ctrl.BackspaceAll()
		m.mu.Lock()
		if m.delStop != nil {
			close(m.delStop)
		}
		stop := make(chan struct{})
		m.delStop = stop
		m.mu.Unlock()
		go func() {
			t := time.NewTicker(90 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					m.ctrl.Backspace()
				}
			}
		}()
	}
	btn.OnPressUp = func(core.PressEvent) {
		m.mu.Lock()
		if m.delStop != nil {
			close(m.delStop)
			m.delStop = nil
		}
		m.mu.Unlock()
	}
	return btn
}

func (m *ime) bottomRow(sig *core.Signal[kbcore.State]) core.Node {
	pageLabel := "123"
	if sig.Get().Page == kbcore.PageSymbols {
		pageLabel = "拼音"
	}
	return rowNode([]core.Node{
		m.keyNode(keySpec{label: "切换键盘", icon: lucide.Globe(), grow: 0.8, alt: true,
			press: func() { m.s.NextInputMode() }}),
		m.keyNode(keySpec{label: pageLabel, grow: 1, alt: true,
			press: func() { m.ctrl.TogglePage() }}),
		m.keyNode(keySpec{label: "空格", grow: 2.6,
			press: func() { m.ctrl.Space() }}),
		m.deleteKey(),
		m.keyNode(keySpec{label: "回车", icon: lucide.CornerDownLeft(), grow: 1, alt: true,
			press: func() { m.ctrl.Enter() }}),
	})
}

func (m *ime) t9Rows() []core.Node {
	digit := func(d byte, sub string) core.Node {
		return m.keyNode(keySpec{label: sub, sub: string(d),
			press: func() { m.pressDigit(d) }})
	}
	return []core.Node{
		rowNode([]core.Node{
			m.keyNode(keySpec{label: "，。", alt: true,
				press: func() { m.ctrl.InsertSymbol("，") },
				long:  func() { m.ctrl.InsertSymbol("。") }}),
			digit('2', "ABC"),
			digit('3', "DEF"),
		}),
		rowNode([]core.Node{digit('4', "GHI"), digit('5', "JKL"), digit('6', "MNO")}),
		rowNode([]core.Node{digit('7', "PQRS"), digit('8', "TUV"), digit('9', "WXYZ")}),
	}
}

func (m *ime) symbolRows() []core.Node {
	sym := func(s string) core.Node {
		return m.keyNode(keySpec{label: s, height: 38, press: func() { m.ctrl.InsertSymbol(s) }})
	}
	rows := [][]string{
		{"1", "2", "3", "4", "5"},
		{"6", "7", "8", "9", "0"},
		{"，", "。", "？", "！", "、"},
		{"：", "；", "“", "”", "…"},
	}
	var out []core.Node
	for _, r := range rows {
		var keys []core.Node
		for _, s := range r {
			keys = append(keys, sym(s))
		}
		out = append(out, rowNode(keys))
	}
	return out
}

func (m *ime) embeddedView(sig *core.Signal[kbcore.State]) core.Node {
	// 页切换靠信号重建键区：用 Each 套一层单元素列表当条件渲染。
	return core.View{
		Style: core.Style{
			Width:      core.Pct(100),
			Height:     core.Pct(100),
			Padding:    core.All(6),
			Gap:        6,
			Background: colBG,
		},
		Children: []core.Node{
			m.candidateBar(sig),
			m.previewRow(sig),
			core.Each(
				func() []kbcore.Page { return []kbcore.Page{sig.Get().Page} },
				func(p kbcore.Page) string {
					if p == kbcore.PageSymbols {
						return "symbols"
					}
					return "t9"
				},
				func(_ *core.Scope, item func() kbcore.Page, _ func() int) core.Node {
					var rows []core.Node
					if item() == kbcore.PageSymbols {
						rows = m.symbolRows()
					} else {
						rows = m.t9Rows()
					}
					return core.View{
						Style:    core.Style{Gap: 6},
						Children: rows,
					}
				}),
			m.bottomRow(sig),
		},
	}
}

// panelView 桌面（macOS/Linux）候选面板：预览+候选，硬件键输入。
func (m *ime) panelView(sig *core.Signal[kbcore.State]) core.Node {
	return core.View{
		Style: core.Style{
			Width:        core.Pct(100),
			Height:       core.Pct(100),
			Background:   colBG,
			CornerRadius: 10,
		},
		Children: []core.Node{
			m.previewRow(sig),
			m.candidateBar(sig),
		},
	}
}

// diagInstance 诊断版键盘：不碰 kbcore/词库/模型，候选栏写死版本标识，
// 九宫格按键直接 insertText。能弹出=appex 启动层与 nsgo 运行时没问题，
// 问题在引擎加载；弹不出=扩展/签名/运行时初始化层的问题。
func diagInstance(s *keyboard.Session) keyboard.Instance {
	key := func(label string, press func()) core.Node {
		return base.Button{
			Label: label,
			Style: core.Style{
				FlexGrow:       1,
				Height:         core.Pt(52),
				AlignItems:     core.AlignCenter,
				JustifyContent: core.JustifyCenter,
				Background:     colKey,
				CornerRadius:   8,
			},
			Children: []core.Node{
				core.Text{Content: label, Style: core.Style{Color: colText, FontSize: 19}},
			},
			OnPress: func(core.PressEvent) { press() },
		}
	}
	digit := func(d string) core.Node {
		return key(d, func() { s.InsertText(d) })
	}
	view := func(cx *core.Scope) core.Node {
		s.SetHeight(312)
		return core.View{
			Style: core.Style{
				Width:      core.Pct(100),
				Height:     core.Pct(100),
				Padding:    core.All(6),
				Gap:        6,
				Background: colBG,
			},
			Children: []core.Node{
				core.View{
					Style: core.Style{
						Height:         core.Pt(44),
						Direction:      core.Row,
						AlignItems:     core.AlignCenter,
						JustifyContent: core.JustifyCenter,
						Background:     colBar,
					},
					Children: []core.Node{
						core.Text{
							Content: "诊断版 v0.1.2-diag：键盘活了（无词库）",
							Style:   core.Style{Color: colAccent, FontSize: 16},
						},
					},
				},
				rowNode([]core.Node{digit("1"), digit("2"), digit("3")}),
				rowNode([]core.Node{digit("4"), digit("5"), digit("6")}),
				rowNode([]core.Node{digit("7"), digit("8"), digit("9")}),
				rowNode([]core.Node{
					key("切换", func() { s.NextInputMode() }),
					key("0", func() { s.InsertText("0") }),
					key("删除", func() { s.DeleteBackward(1) }),
				}),
			},
		}
	}
	return keyboard.Instance{View: view}
}
