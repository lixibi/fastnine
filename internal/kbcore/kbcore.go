// Package kbcore 是键盘的纯逻辑层：按键 -> t9.Session -> 候选 -> 上屏，
// 不依赖任何 UI 框架，宿主（iOS 键盘扩展 / 桌面面板 / 测试替身）
// 只需实现 Host 接口。nsgo 的 keyboard.Session 天然满足 Host。
package kbcore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"t9ime/internal/t9"
)

// Host 宿主文本通道。方法语义与 nsgo keyboard.Session 一致：
// InsertText 替换当前 marked text 上屏；SetMarkedText 设组合串。
type Host interface {
	InsertText(text string)
	DeleteBackward(count int)
	SetMarkedText(text string, selectedLocation, selectedLength int)
	NextInputMode()
	Dismiss()
}

// Page 键盘页。
type Page int

const (
	PageT9      Page = iota // 九宫格拼音
	PageSymbols             // 数字符号
)

// State 给 UI 渲染的不可变快照。
type State struct {
	Ready      bool
	Err        string
	Page       Page
	Digits     string   // 正在打的数字串
	Preview    string   // 预览行：数字串（无拼音段词库，不显示拼音）
	Candidates []string // 候选文本，首选在 [0]
	Composing  bool
}

// Engine 解码引擎（词库+模型+解码器），进程内单例复用：
// iOS 键盘扩展每次唤起不一定是新进程，重复加载白费内存和时间。
type Engine struct {
	dec   *t9.Decoder
	model *t9.NeuralModel
	lx    *t9.Lexicon
	// Source 实际加载路径说明（诊断用，容器应用/日志可见）。
	Source string
}

var (
	engineOnce sync.Once
	engineInst *Engine
	engineErr  error
)

// SharedEngine 加载（或返回已加载的）共享引擎。
// 查找顺序：$T9IME_DATA_DIR、可执行文件旁 resources/（appex 内
// copyResources 的落点）、可执行文件旁、当前目录 resources/、
// 当前目录 data/（桌面开发）。词库走 OpenCompactLexicon 的 mmap
// 只读路径，不占堆；模型 int8 常驻约 4.6MB。
func SharedEngine() (*Engine, error) {
	engineOnce.Do(func() {
		engineInst, engineErr = loadEngine(candidateDirs())
	})
	return engineInst, engineErr
}

func candidateDirs() []string {
	var dirs []string
	if d := os.Getenv("T9IME_DATA_DIR"); d != "" {
		dirs = append(dirs, d)
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		dirs = append(dirs,
			filepath.Join(dir, "resources"),
			dir,
			filepath.Join(dir, "..", "resources"),
		)
	}
	dirs = append(dirs, "resources", "data", ".")
	return dirs
}

func loadEngine(dirs []string) (*Engine, error) {
	var tried []string
	for _, dir := range dirs {
		lexPath := filepath.Join(dir, "lexicon.t9lx")
		modelPath := filepath.Join(dir, "sentence-model.safetensors")
		if _, err := os.Stat(lexPath); err != nil {
			tried = append(tried, lexPath)
			continue
		}
		lx, err := t9.OpenCompactLexicon(lexPath)
		if err != nil {
			return nil, fmt.Errorf("打开词库 %s: %w", lexPath, err)
		}
		var model *t9.NeuralModel
		if _, err := os.Stat(modelPath); err == nil {
			model, err = t9.LoadNeuralModel(modelPath)
			if err != nil {
				_ = lx.Close()
				return nil, fmt.Errorf("加载模型 %s: %w", modelPath, err)
			}
		}
		dec := t9.NewDecoder(lx, t9.NewFreqBigramScorer(lx, t9.DefaultScorerParams()),
			t9.DefaultDecoderConfig())
		return &Engine{dec: dec, model: model, lx: lx,
			Source: fmt.Sprintf("%s (%s)", dir, lx.Source)}, nil
	}
	return nil, fmt.Errorf("找不到 lexicon.t9lx，试过: %s", strings.Join(tried, ", "))
}

// LoadEngineBytes 从内存字节建引擎：nsgo ReadAsset 回退路径
// （appex 内文件路径不可达时）。词库字节会被长期引用，堆上多占
// 约 12MB——能走 mmap 路径就不要用这个，见 README 资源方案。
func LoadEngineBytes(lexicon, model []byte) (*Engine, error) {
	lx, err := t9.LoadCompactBytes(lexicon)
	if err != nil {
		return nil, err
	}
	var m *t9.NeuralModel
	if len(model) > 0 {
		m, err = t9.ParseNeuralModel(model)
		if err != nil {
			_ = lx.Close()
			return nil, err
		}
	}
	dec := t9.NewDecoder(lx, t9.NewFreqBigramScorer(lx, t9.DefaultScorerParams()),
		t9.DefaultDecoderConfig())
	return &Engine{dec: dec, model: m, lx: lx, Source: "bytes"}, nil
}

// LoadEnginePaths 按显式路径建引擎（原生 Swift 键盘壳用：词库/模型在
// appex bundle 内，宿主把 Bundle 路径传进来）。词库走 mmap 只读；
// modelPath 为空或文件不存在时无神经重排、只用占位 LM。
func LoadEnginePaths(lexPath, modelPath string) (*Engine, error) {
	lx, err := t9.OpenCompactLexicon(lexPath)
	if err != nil {
		return nil, fmt.Errorf("打开词库 %s: %w", lexPath, err)
	}
	var model *t9.NeuralModel
	if modelPath != "" {
		if _, err := os.Stat(modelPath); err == nil {
			model, err = t9.LoadNeuralModel(modelPath)
			if err != nil {
				_ = lx.Close()
				return nil, fmt.Errorf("加载模型 %s: %w", modelPath, err)
			}
		}
	}
	dec := t9.NewDecoder(lx, t9.NewFreqBigramScorer(lx, t9.DefaultScorerParams()),
		t9.DefaultDecoderConfig())
	return &Engine{dec: dec, model: model, lx: lx,
		Source: fmt.Sprintf("%s (%s)", lexPath, lx.Source)}, nil
}

// NewSession 新建一个解码会话（每个键盘 Session 一个）。
func (e *Engine) NewSession() *t9.Session {
	return t9.NewSession(e.dec, e.model, t9.DefaultSessionConfig())
}

// Controller 一个键盘实例的逻辑控制器。所有方法可从任意 goroutine
// 调用（内部加锁串行化 Session）；状态变化经 OnChange 通知，
// 回调在调用方 goroutine 执行，UI 层负责 Post 到引擎线程。
type Controller struct {
	mu      sync.Mutex
	host    Host
	engine  *Engine
	sess    *t9.Session
	page    Page
	cands   []t9.Candidate
	gen     int // 每次按键自增，防抖 Full 刷新用它丢弃过期结果
	loadErr error

	// OnChange 状态变化回调（可为 nil）。
	OnChange func(State)
}

// NewController 建控制器。engine 为 nil 时键盘只出符号页/直通键，
// 候选栏显示错误（资源没进包时不至于整键盘瘫痪）。
func NewController(host Host, engine *Engine, loadErr error) *Controller {
	c := &Controller{host: host, engine: engine, loadErr: loadErr}
	if engine != nil {
		c.sess = engine.NewSession()
	}
	return c
}

// SetEngine 异步加载完成后注入引擎（键盘先出界面、引擎后到）。
func (c *Controller) SetEngine(engine *Engine, loadErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess != nil && engine != nil {
		return // 已有引擎，重复注入直接忽略，防会话被重置
	}
	c.engine = engine
	c.loadErr = loadErr
	if engine != nil && c.sess == nil {
		c.sess = engine.NewSession()
	}
	c.notifyLocked()
}

// State 当前快照。
func (c *Controller) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stateLocked()
}

func (c *Controller) stateLocked() State {
	st := State{Page: c.page, Ready: c.sess != nil}
	if c.loadErr != nil {
		st.Err = c.loadErr.Error()
	}
	if c.sess != nil {
		st.Digits = c.sess.Digits()
		st.Preview = st.Digits
		st.Composing = st.Digits != ""
		for _, cand := range c.cands {
			st.Candidates = append(st.Candidates, cand.Text)
		}
	}
	return st
}

func (c *Controller) notifyLocked() {
	if c.OnChange != nil {
		c.OnChange(c.stateLocked())
	}
}

// refreshLocked 按等级刷新候选并同步 marked text（首选候选作组合串，
// 与 iOS 拼音键盘习惯一致；无候选时组合串显示数字串本身）。
func (c *Controller) refreshLocked(level t9.CandidateLevel) {
	if c.sess == nil {
		return
	}
	if c.sess.Digits() == "" {
		c.cands = nil
		c.host.SetMarkedText("", 0, 0)
		return
	}
	c.cands = c.sess.CandidatesLevel(level)
	marked := c.sess.Digits()
	if len(c.cands) > 0 {
		marked = c.cands[0].Text
	}
	c.host.SetMarkedText(marked, -1, -1)
}

// PressDigit 按九宫格数字键（'2'..'9'）：先 Fast 候选立刻上栏，
// 返回代次号，UI 停顿后凭它调 RefreshFull 做全量重排。
func (c *Controller) PressDigit(d byte) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if c.sess != nil && c.sess.PushKey(d) {
		c.refreshLocked(t9.LevelFast)
	}
	c.notifyLocked()
	return c.gen
}

// RefreshFull 防抖到点后全量重排。gen 不是最新代次（用户又按键了）
// 或 ctx 已取消时直接放弃，不动当前候选。
func (c *Controller) RefreshFull(ctx context.Context, gen int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen != c.gen || c.sess == nil || c.sess.Digits() == "" {
		return
	}
	c.cands = c.sess.CandidatesContext(ctx, t9.LevelFull)
	if len(c.cands) > 0 {
		c.host.SetMarkedText(c.cands[0].Text, -1, -1)
	}
	c.notifyLocked()
}

// Backspace 退一键；组合串空时删宿主已上屏一字。返回是否处理了。
func (c *Controller) Backspace() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if c.sess != nil && c.sess.Backspace() {
		c.refreshLocked(t9.LevelFast)
		c.notifyLocked()
		return true
	}
	c.host.DeleteBackward(1)
	c.notifyLocked()
	return true
}

// BackspaceAll 长按删除：清组合串；无组合串时连删宿主文字由 UI
// 定时重复调用 Backspace 实现，这里只清组合。
func (c *Controller) BackspaceAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if c.sess != nil && c.sess.Digits() != "" {
		c.sess.ResetComposing()
		c.refreshLocked(t9.LevelFast)
	}
	c.notifyLocked()
}

// commitLocked 上屏文本并推进会话；剩余数字串继续解码。
func (c *Controller) commitLocked(text string, consume int) {
	if c.sess != nil {
		c.sess.CommitText(text, consume)
	}
	c.host.InsertText(text)
	c.refreshLocked(t9.LevelFast)
}

// Choose 点选候选：多词候选只上屏第一个词、剩余键位继续解码
// （逐词选词）；单词候选整词上屏。
func (c *Controller) Choose(i int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i < 0 || i >= len(c.cands) {
		return false
	}
	c.gen++
	cand := c.cands[i]
	if len(cand.Words) > 1 {
		c.commitLocked(cand.Words[0], cand.WordDigits[0])
	} else {
		c.commitLocked(cand.Text, cand.Digits)
	}
	c.notifyLocked()
	return true
}

// ChooseWhole 长按候选：整句候选一次上屏。
func (c *Controller) ChooseWhole(i int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i < 0 || i >= len(c.cands) {
		return false
	}
	c.gen++
	cand := c.cands[i]
	c.commitLocked(cand.Text, cand.Digits)
	c.notifyLocked()
	return true
}

// Space 空格：组合中上屏首选整句；无组合时打空格。
func (c *Controller) Space() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if len(c.cands) > 0 {
		cand := c.cands[0]
		c.commitLocked(cand.Text, cand.Digits)
	} else {
		c.host.InsertText(" ")
	}
	c.notifyLocked()
}

// Enter 回车：组合中先上屏首选再换行；无组合直接换行。
func (c *Controller) Enter() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if len(c.cands) > 0 {
		cand := c.cands[0]
		c.commitLocked(cand.Text, cand.Digits)
	}
	c.host.InsertText("\n")
	c.notifyLocked()
}

// InsertSymbol 标点/数字符号直通上屏；组合中先上屏首选再打符号
// （中文输入法惯例），符号本身进上文供神经模型看。
func (c *Controller) InsertSymbol(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if len(c.cands) > 0 {
		cand := c.cands[0]
		c.commitLocked(cand.Text, cand.Digits)
	}
	if c.sess != nil {
		// 符号进上文但不消费键位
		c.sess.CommitText(s, 0)
	}
	c.host.InsertText(s)
	c.refreshLocked(t9.LevelFast)
	c.notifyLocked()
}

// TogglePage 切换九宫格/数字符号页。
func (c *Controller) TogglePage() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.page == PageT9 {
		c.page = PageSymbols
	} else {
		c.page = PageT9
	}
	c.notifyLocked()
}

// SetPage 切到指定页。
func (c *Controller) SetPage(p Page) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.page = p
	c.notifyLocked()
}

// SyncContext 宿主上文变化（切应用/删字/光标移动）时同步：
// 只在无组合串时采纳，避免打断正在打的串。
func (c *Controller) SyncContext(before string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess == nil || c.sess.Digits() != "" {
		return
	}
	if before == c.sess.Committed() {
		return
	}
	// 上文太长只取尾部（神经 KV 上下文有限，Session 内部也会截）
	if r := []rune(before); len(r) > 64 {
		before = string(r[len(r)-64:])
	}
	c.sess.SetContext(before)
}

// CommitComposition 系统要求定稿（失焦/切键盘）：上屏首选。
func (c *Controller) CommitComposition() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if len(c.cands) > 0 {
		cand := c.cands[0]
		c.commitLocked(cand.Text, cand.Digits)
	} else if c.sess != nil && c.sess.Digits() != "" {
		// 无候选：数字串原样上屏，别把用户打的吞了
		d := c.sess.Digits()
		c.commitLocked(d, len(d))
	}
	c.notifyLocked()
}

// Reset 系统要求重置组合状态（不上屏）。
func (c *Controller) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if c.sess != nil {
		c.sess.ResetComposing()
	}
	c.cands = nil
	c.host.SetMarkedText("", 0, 0)
	c.notifyLocked()
}
