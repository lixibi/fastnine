// Command keyboard 是九宫格拼音键盘扩展入口（nsgo RunKeyboard）。
// iOS 上跑在 PlugIns/Keyboard.appex 里，Linux 上走 IBus 面板，
// macOS 走 InputMethodKit；界面与逻辑共用 internal/kbcore。
package main

import (
	"context"
	"log"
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

func main() {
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

	// 资源回退：文件路径加载失败时经 nsgo assets 读字节再建引擎
	// （堆多占约 12MB，只作兜底，正常走 appex 内 resources/ 的 mmap）。
	if !m.ctrl.State().Ready {
		var lex, model []byte
		var got int
		done := func() {
			got++
			if got < 2 {
				return
			}
			if eng, err := kbcore.LoadEngineBytes(lex, model); err == nil {
				m.ctrl.SetEngine(eng, nil)
			}
		}
		cx.ReadAsset("asset:lexicon.t9lx", func(data []byte, err error) {
			if err == nil {
				lex = data
			}
			done()
		})
		cx.ReadAsset("asset:sentence-model.safetensors", func(data []byte, err error) {
			if err == nil {
				model = data
			}
			done()
		})
	}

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
								return "词库加载失败"
							case !st.Ready:
								return "加载中…"
							case !st.Composing:
								return "九宫格拼音"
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
