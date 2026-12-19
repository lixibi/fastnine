// Command t9ime 是九宫格拼音的容器应用：说明怎么启用键盘，
// 加一个测试输入框。真正的键盘在 cmd/keyboard（Keyboard.appex）。
package main

import (
	"github.com/nsgo-dev/nsgo"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/ui"
)

// diagMode 由诊断构建经 -ldflags "-X main.diagMode=1" 注入（与键盘
// 扩展同名变量，链接器对两个 main 包都设值）。诊断版标题带标识。
var diagMode string

func main() {
	nsgo.Run(Root, nsgo.Appearance(core.AppearanceDark))
}

var (
	colBG     = core.RGB(0x1C1E22)
	colCard   = core.RGB(0x23262C)
	colText   = core.RGB(0xE8EAED)
	colMuted  = core.RGB(0x9AA0A6)
	colAccent = core.RGB(0x83A598)
)

func Root(cx *core.Scope) core.Node {
	draft := core.NewSignal(cx, "")
	step := func(n, text string) core.Node {
		return core.View{
			Style: core.Style{Direction: core.Row, Gap: 10, AlignItems: core.AlignCenter},
			Children: []core.Node{
				core.Text{
					Content: n,
					Style:   core.Style{Color: colAccent, FontSize: 15},
				},
				core.Text{
					Content: text,
					Style:   core.Style{Color: colText, FontSize: 15},
				},
			},
		}
	}
	return core.View{
		Style: core.Style{
			Width:      core.Pct(100),
			Height:     core.Pct(100),
			Padding:    core.All(20),
			Gap:        16,
			Background: colBG,
		},
		Children: []core.Node{
			core.Text{
				ContentFunc: func() string {
					if diagMode == "1" {
						return "九宫格拼音 v0.1.2-diag 诊断版"
					}
					return "九宫格拼音 v0.1.2"
				},
				Style: core.Style{Color: colText, FontSize: 28},
			},
			core.Text{
				Content: "九键整句解码 + 神经重排，模糊音只扣分不关闭，完全离线，不需要完全访问。",
				Style:   core.Style{Color: colMuted, FontSize: 14, LineHeight: 20},
			},
			core.View{
				Style: core.Style{
					Padding:      core.All(16),
					Gap:          12,
					Background:   colCard,
					CornerRadius: 12,
				},
				Children: []core.Node{
					core.Text{
						Content: "启用键盘",
						Style:   core.Style{Color: colText, FontSize: 17},
					},
					step("1", "打开系统「设置」"),
					step("2", "通用 → 键盘 → 键盘"),
					step("3", "添加新键盘 → 选「九宫格」"),
					step("4", "打字时点地球键切换到它"),
				},
			},
			core.Text{
				Content: "在这里试打：",
				Style:   core.Style{Color: colMuted, FontSize: 14},
			},
			ui.Input{
				Placeholder: "切到九宫格键盘打几个字…",
				Value:       draft.Get,
				OnChange:    draft.Set,
				TestID:      "draft",
			},
		},
	}
}
