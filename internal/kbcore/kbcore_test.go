package kbcore

import (
	"context"
	"strings"
	"testing"
)

type fakeHost struct {
	text   strings.Builder
	marked string
}

func (h *fakeHost) InsertText(s string) { h.marked = ""; h.text.WriteString(s) }
func (h *fakeHost) DeleteBackward(n int) {
	r := []rune(h.text.String())
	if n > len(r) {
		n = len(r)
	}
	h.text.Reset()
	h.text.WriteString(string(r[:len(r)-n]))
}
func (h *fakeHost) SetMarkedText(s string, _, _ int) { h.marked = s }
func (h *fakeHost) NextInputMode()                   {}
func (h *fakeHost) Dismiss()                         {}

func testController(t *testing.T) (*Controller, *fakeHost) {
	t.Helper()
	if testing.Short() {
		t.Skip("需要真实词库，-short 跳过")
	}
	eng, err := loadEngine([]string{"../../resources"})
	if err != nil {
		t.Fatalf("加载引擎: %v", err)
	}
	h := &fakeHost{}
	return NewController(h, eng, nil), h
}

func press(c *Controller, digits string) int {
	gen := 0
	for i := 0; i < len(digits); i++ {
		gen = c.PressDigit(digits[i])
	}
	return gen
}

func TestTypeChooseSpace(t *testing.T) {
	c, h := testController(t)
	// jin chang 模糊打法（经常）：54624264
	gen := press(c, "54624264")
	st := c.State()
	if !st.Composing || len(st.Candidates) == 0 {
		t.Fatalf("应有候选: %+v", st)
	}
	if h.marked != st.Candidates[0] {
		t.Fatalf("marked 应为首选 %q，实际 %q", st.Candidates[0], h.marked)
	}
	c.RefreshFull(context.Background(), gen)
	st = c.State()
	found := false
	for _, cand := range st.Candidates {
		if cand == "经常" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Full 候选里应有「经常」: %v", st.Candidates)
	}
	c.Space()
	if h.text.String() == "" || c.State().Composing {
		t.Fatalf("空格应上屏首选并结束组合: text=%q state=%+v", h.text.String(), c.State())
	}
}

func TestChooseFirstWordThenRest(t *testing.T) {
	c, h := testController(t)
	// wo jing chang qu chao shi：我经常去超市
	press(c, "965462426478242674")
	st := c.State()
	if len(st.Candidates) == 0 {
		t.Fatal("应有候选")
	}
	before := st.Digits
	if !c.Choose(0) {
		t.Fatal("Choose(0) 应成功")
	}
	st = c.State()
	if h.text.String() == "" {
		t.Fatal("点选应上屏第一个词")
	}
	if len(st.Digits) >= len(before) {
		t.Fatalf("上屏后剩余键位应变短: %q -> %q", before, st.Digits)
	}
}

func TestBackspaceAndSymbolAndEnter(t *testing.T) {
	c, h := testController(t)
	press(c, "546")
	c.Backspace()
	if got := c.State().Digits; got != "54" {
		t.Fatalf("退格后数字串应为 54，实际 %q", got)
	}
	c.BackspaceAll()
	if c.State().Composing {
		t.Fatal("长按删除应清组合")
	}
	// 无组合打标点直通
	c.InsertSymbol("。")
	if h.text.String() != "。" {
		t.Fatalf("标点应直通: %q", h.text.String())
	}
	// 组合中打标点先上屏首选
	press(c, "54624264")
	c.InsertSymbol("，")
	if !strings.HasSuffix(h.text.String(), "，") || c.State().Composing {
		t.Fatalf("组合中标点应先上屏再打符号: %q %+v", h.text.String(), c.State())
	}
	c.Enter()
	if !strings.HasSuffix(h.text.String(), "\n") {
		t.Fatalf("回车应换行: %q", h.text.String())
	}
	// 无组合退格删宿主文字
	c.Backspace()
	if strings.HasSuffix(h.text.String(), "\n") {
		t.Fatal("无组合退格应删宿主一字")
	}
}

func TestStaleFullIgnored(t *testing.T) {
	c, _ := testController(t)
	gen := press(c, "5462")
	press(c, "4") // 又按一键，gen 过期
	before := c.State().Candidates
	c.RefreshFull(context.Background(), gen)
	after := c.State().Candidates
	if strings.Join(before, "|") != strings.Join(after, "|") {
		t.Fatal("过期代次的 Full 刷新不应改变候选")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.RefreshFull(ctx, c.gen) // 已取消：降级 Fast，不应崩
}

func TestNoEngineDegrades(t *testing.T) {
	h := &fakeHost{}
	c := NewController(h, nil, errFake)
	c.PressDigit('5')
	c.InsertSymbol("5")
	c.Space()
	if h.text.String() != "5 " {
		t.Fatalf("无引擎时符号/空格应直通: %q", h.text.String())
	}
	if c.State().Err == "" {
		t.Fatal("无引擎应暴露错误")
	}
}

var errFake = &fakeError{"no lexicon"}

type fakeError struct{ s string }

func (e *fakeError) Error() string { return e.s }
