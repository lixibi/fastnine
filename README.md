# t9ime — 中文九宫格拼音输入法（v0.2.0：原生 Swift 键盘壳 + Go 核心）

按 Naimer Keyboard 的公式做整句解码：

```
选让  P(text)^λ × P(keys|text)  最大的整句
即 argmax  λ·log P(text) + log P(keys|text)，λ 默认 0.933（可调）
```

- **P(keys|text) 通道模型**：词 → 拼音 → T9 数字串。精确匹配满分；
  模糊音（in/ing、an/ang、en/eng、ian/iang、uan/uang、zh/z、ch/c、sh/s、
  n/l、f/h）永远允许、只扣分——前后鼻音不分是刚需，不能关模糊；
  简拼（每字只打声母首字母）允许、扣更多分。
- **P(text) 语言模型**：束搜索内仍是词频 + 字搭配占位打分（`Scorer` 接口）；
  束搜索产出 top32 候选池后，由**神经重排模型**按门控规则重排（第二版新增，
  见下）。
- **整句束搜索**（beam 默认 16）：保留整句假设往前推，
  前面的词能被后面的输入改掉，不逐词定稿。

核心是纯 Go、无 cgo、无任何平台 UI 依赖，为的是能塞进手机键盘扩展。
目标平台手机（iOS 优先，见「下一步」）。

## iOS 壳路线变更（2026-12-19，v0.2.0）

nsgo 键盘版真机（iOS 16，巨魔安装）主 app 能开、切键盘立刻弹回英文；
诊断版（无引擎只出 UI）与 A（完全访问）/B（codesign ad-hoc）/C（entitlements
规范化）三变体全不出界面，死在 appex 启动层。核 nsgo v0.7.0 源码：
键盘 principal class 是 Go init 里阻塞等 RunKeyboard 后用 purego 动态
注册的，这条链在真机扩展里起不来，无一改就活的确凿修法。

v0.2.0 起 iOS 改原生壳：`ios/keyboard/` Swift UIInputViewController
（九宫格+候选栏+符号页，深色灰青同原设计），`ios/app/` 极简容器应用，
`ios/bridge/` 把 kbcore 编成 c-archive 静态库，JSON 接口
（init/pressDigit/refreshFull/choose/space/…，上屏动作随回复返回）。
词库/模型在 appex bundle 内，mmap 只读，引擎后台加载、界面先出。
CI（`.github/workflows/ios-ipa.yml` + `ci/build_native.py`）在 macOS
runner 上 swiftc 手工组装 app+appex，ldid 伪签名（变体 C entitlements），
巨魔安装。nsgo 版代码保留作桌面/Linux 面板，不再出 iOS 包。

## 怎么跑

Go 在 `~/workspace/nsgo-hello/go/bin/go`（1.27.3）。`/tmp` 是 512M tmpfs，
构建时把 GOTMPDIR 指到工程内：

```bash
cd ~/workspace/t9-ime
export GOTMPDIR=$PWD/gotmp
GO=~/workspace/nsgo-hello/go/bin/go

$GO run ./cmd/t9ime 54624264        # jin chang（模糊）-> 经常
$GO run ./cmd/t9ime 546226          # jin can（双模糊）-> 经常（压过进餐/金灿类）
$GO run ./cmd/t9ime 76              # 什么简拼
$GO run ./cmd/t9ime -i              # 交互模式
$GO run ./cmd/buildlex              # 离线编译紧凑词库 data/lexicon.t9lx
$GO run ./cmd/benchlex -mode compact # 量加载/堆/解码延迟（-mode legacy 对照旧版）
$GO run ./cmd/keysim                 # 逐键模拟：每键延迟/最终命中/整串重算基线（-sweep 扫策略）
$GO run ./cmd/eval                  # 评测（64 句，精确/模糊 + 神经重排；-yaml 走旧后端对照）
$GO run ./cmd/eval -neural=false    # 第一版（无神经重排）
$GO run ./cmd/eval -sweep 0,0.5,1,2,3,5,8,100   # 扫融合权重
$GO run ./cmd/t9ime -neural=false 54624264       # demo 关神经重排
$GO test ./...                      # 单元测试
```

demo 输出带分数拆解：`总分 = λ×LM 分 + 通道分`，重排后另有融合分。

## 词库

白霜拼音 rime-frost 的 `cn_dicts/base.dict.yaml`（词表）+
`cn_dicts/8105.dict.yaml`（单字表），GPL-3.0，来源与许可证见
[data/SOURCE.md](data/SOURCE.md)。另有自写个人词库
[data/custom.txt](data/custom.txt)（个人词库，暂空；常用高频词靠白霜自带词频）。

词条 371,870 条；索引键 1,689,258 个（精确键 + 模糊变体键 + 简拼键）、
posting 2,371,279 条（每键按先验分截断到 80）。

第五版瘦词库：离线把同一份索引无损编译成紧凑二进制
`data/lexicon.t9lx`（`cmd/buildlex`，格式见 `internal/t9/compact.go` 头注释）——
词条按词排序前置编码、权重 varint、拼音音节 ID 9 位打包；
索引键排序前置编码、posting 用 entryID delta varint + 扣分代码流；
字搭配 bigram 按首字分组 varint。各段切 2KB 块逐块 flate 压缩，
运行时 mmap 只读（标准库 syscall，不引 x/sys；失败回退整文件读入）
+ LRU 块缓存封顶 8MB。模糊/简拼变体仍预展开在索引里（查询时
生成要逆推音节边界、且要复现变体截断与每键 Top80 截断，
行为等价风险大；序列化现成索引保证逐项一致，文件大小代价见下）。

实测（`cmd/benchlex`，本机共享 CPU 噪声大）：

| 指标 | 旧 YAML 后端 | 紧凑二进制 |
|---|---|---|
| 文件 | YAML 共约 10.0MB | 13.55MB（剥拼音段 12.17MB，键盘版用这个） |
| 加载 | 约 7.6 秒 | 约 3~44ms（mmap + 解析目录） |
| 堆增量（加载后） | 约 299MB | 约 1.3MB |
| 堆增量（解码 64 句后） | 约 299MB | 约 10.4MB（块缓存封顶 8MB + 目录/词条缓存） |
| 解码延迟（精确/模糊，热） | 约 59/35 ms/句 | 约 70/41 ms/句（同量级，慢约两成） |

文件比 YAML 大是实话：索引展开了 169 万键的模糊变体，压缩后仍
大于源文本；换来的是加载从秒级到毫秒级、常驻从 300MB 到约 10MB，
进 iOS 键盘扩展（上限几十 MB）没问题，加上神经模型 4.6MB 与
KV 缓存约 0.6MB，总量约 16MB。旧后端保留对照：各命令加 `-yaml`。
行为一致性：`go test` 全量对拍 169 万键/237 万 posting 逐条一致，
64 句评测两后端输出逐字相同（首选 68.8%/67.2%、召回 84.4%/82.8%）。

## 神经重排（第二版）

模型：houko/pinyin-ime-reranker-4M（4.25M 参数字级 Transformer，
6 层/192 维/4 头/上下文 64，int8 量化 4,486,280 字节，权重 Apache-2.0，
来源与 sha256 见 [data/SOURCE.md](data/SOURCE.md)）。
纯 Go 手写推理（`internal/t9/neural.go`，无 cgo 无第三方依赖）：
safetensors 解析、int8 按行反量化、Pre-LN 因果注意力、
**GELU 精确 erf 形式**、候选**首字由前缀末位预测**（不漏首字）、
分数为每字平均 logP。int8 矩阵保持 int8 常驻（约 4.5MB，实测堆增量 4.6MB），
不展开 float32（`Dequantize()` 可选展开，约 18MB、快约 1.4 倍，键盘扩展别开）。

接入（`internal/t9/rerank.go`）：束搜索产出 top32 候选池，门控重排——

1. 首选是整串精确词库命中（单个词、通道零扣分）时不推翻；
2. 只比较覆盖整串按键、与首选同字数的候选，不同字数位置不动；
3. 融合分 = 原总分 + weight × 神经每字分 × 字数，weight 默认 1.0
   （扫描见评测结果；64 句样本小，0.5/1/2 之间只差 1 句，过拟合风险大，
   取中间值不追单句）。`-neural=false` 或 weight=0 与第一版完全一致。

延迟（第三版治速度，`internal/t9/neural_fast.go`）：三招叠加——
候选前缀树共享（共享前缀只算一次、叶子不做前向、兄弟共享
logsumexp）、KV 缓存增量（每位置 K/V 存下，新字只算自己；
`NeuralSession` 供逐键复用上文）、点积常数优化（单位置 4 行交错、
前沿 4 节点批处理 GEMM 摊权重转换）。不引第三方推理库、不上 cgo、
不展开 float32 权重。实测（本机 AMD EPYC 共享 CPU、噪声大，取多轮最小值；
第二版同机单候选 10 字约 58ms、20 候选池单线程约 1.0 秒）：

| 场景 | 第二版 | 第三版 |
|---|---|---|
| 单候选（10 字） | 约 58ms | 约 45ms（点积核优化；单候选无共享可吃） |
| 20 候选池单线程 | 约 1.0 秒 | **约 59ms**（约 17 倍） |
| 20 候选池 4 线程 | 约 0.78 秒 | 约 196ms（切块毁前缀共享，反而更慢，默认单线程） |
| 逐键重排（上文已进会话） | — | 约 72ms |
| 逐键单步（喂一字+词表头） | — | 约 6ms |

共享率（20 候选 × 10 字真实池形态）：总字数 200，前缀树内部节点 16，
实际位置前向 17 次、词表头 17 次（逐条打分是 220/200 次）。
剩余热点：共享链上单位置点积（`linear` 占约 52%）+ 批处理点积
（约 32%）；词表头剪枝试过 bound 太松没用，8 行交错点积实测更慢。
再往下压要汇编 SIMD（amd64 AVX2 + arm64 NEON 双份、纯 Go 回退），
或把模型挪进解码搜索减少候选数。分数与第二版差只来自点积累加顺序，
对拍最大差 7.5e-07，评测命中率不变（59.4%/54.7%）。

内存：常驻仍是 int8 约 4.6MB；KV 缓存每位置 9216B（6 层×2×192×4B），
会话满 64 位置约 576KB；前缀树瞬时约 293KB（含 128KB logits 缓冲，
scratch 池复用）。

## 分数权重（默认值）

通道扣分（对数域，`internal/t9/channel.go` 的 `ChannelConfig`）：

| 项 | 扣分 |
|---|---|
| 前后鼻音韵母模糊（每音节） | 1.0 |
| 声母模糊 zh/z、ch/c、sh/s、n/l（每音节） | 1.4 |
| f/h 模糊（每音节） | 1.8 |
| 简拼 | 2.0 + 0.5/字 |
| 一个词最多模糊音节数 / 变体键数 | 3 / 16 |

语言模型（`internal/t9/scorer.go` 的 `ScorerParams`）：

```
log P(word|prev) ≈ LogWeight(word) + 0.6×字数 − 1.0（每词）
                   − 2.0（单字额外）+ 0.35×log P(word首字 | prev末字)
```

`LogWeight` 是词频对数，词表与单字表分别按各自总量归一。
λ=0.933、beam=16。评测里试过 λ=0.8 略好（+1 句），样本太小不算数，
保持 Naimer 的参考值。

## 评测结果

64 句（日常常用高频词句 + 前后鼻音易混句，[eval/sentences.txt](eval/sentences.txt)），
整句完全对才算命中。完整输出见 [eval/results.md](eval/results.md)。

| 打法 | 第一版首选 | 第三版首选 | **第四/五版首选** | 前三 | 池召回 | 贪心基线 |
|---|---|---|---|---|---|---|
| 精确拼音 | 33/64 = 51.6% | 38/64 = 59.4% | **44/64 = 68.8%** | 51/64 = 79.7% | 54/64 = 84.4% | 29/64 = 45.3% |
| 前后鼻音模糊（丢 g） | 31/64 = 48.4% | 35/64 = 54.7% | **43/64 = 67.2%** | 50/64 = 78.1% | 53/64 = 82.8% | 21/64 = 32.8% |

第四版治召回（诊断与扫描全表见 eval/results.md）：真凶不是束宽，
是**同尾词去重**——旧版每个位置同尾词只留最好一条、句末也剪，
池子实际只有 16 条且每种尾词只剩一条，「手机银行不太好」把同尾的
「手机信号不太好」直接顶出池。24 句未进池里 17 句金标准分高于池尾分，
纯属被去重杀掉；beam 放宽到 128、pool 放到 100 召回纹丝不动（实测全表）。
修法：句末不剪、同尾词保留 4 条（TailCap）、池子真给到 32 条；
池同首/同尾限额实测反而伤召回（金标准常与首选同首同尾），默认不开。
重排只给总分距首选 ≤6 的候选打分（MaxGap），命中不变、省约四分之一重排延迟。
新默认 beam16/pool32/tailcap4/maxgap6；旧数字复现：
`go run ./cmd/eval -beam 16 -pool 20 -tailcap 1 -pooltailcap 1 -maxgap 0`。

权重扫描（第四版，首选精确/模糊）：0→33/31，0.5→44/43，1→44/43，
1.5→45/44，2~3→44/43，5→43/42。64 句样本下 1 与 1.5 只差 1 句，
统计上分不开，默认保持 1.0 不追单句。

读法：召回 62.5%→84.4%，首选 +9.4 / +12.5 个百分点。剩下的：
未进池 10/11 句多为占位 LM 分数真低（宽束排位 133~457）；
进了池没选对的还有 10 句——瓶颈已从召回转移到重排融合/占位 LM。
第五版瘦词库不改解码行为，数字与第四版逐项一致。第六版逐键增量见下节。

## 逐键增量解码（第六版）

真键盘入口是 `Session`（`internal/t9/session.go`，纯 Go 无 UI 依赖）：
`PushKey/Backspace/Commit/CommitFirstWord/Reset/ResetComposing/SetContext`
+ `Candidates()`。候选带 `Digits/WordDigits`（覆盖键位数），
选词上屏消费对应键位、剩余数字串继续解码；已上屏上文常驻
NeuralSession KV 逐字推进，占位 LM 字搭配也用上文末字播种。

增量束与整句 `Decode` **逐位等价**，不是近似：`beams[pos]` 的贡献
全来自 `<pos`，新按一键只补算落到新末位的展开（至多 MaxKeyLen 个
位置，顺序与整串一致）；退格不存快照，被剪过的末位束按原顺序重算。
中间状态候选 = 覆盖已输入全部键位的整句假设池（同一 selectPool），
不给未覆盖完的补全。单测对每个前缀与整串解码对拍（含真词库长句、
退格改键重打）。

神经重排分级（防抖归 UI 层，核心给分级+可取消接口）：
`LevelFast` 只原分数；`LevelAuto`（默认）4 键起重排、只给同字数且
总分距首选 ≤2.5、至多 8 个候选打分，分数按候选文本会话缓存
（退格重打命中）；`LevelFull` 与整句版同口径（gap6 不限个数），
UI 停顿/上屏前调用。`CandidatesContext` ctx 取消时降级 Fast。

逐键模拟（`cmd/keysim`，64 句逐键喂入，本机共享 CPU 噪声大）：

| 指标 | 精确 | 模糊 |
|---|---|---|
| 最终首选 Auto / Full / 整句版 | 43/44/44（67.2%/68.8%/68.8%） | 42/43/43（65.6%/67.2%/67.2%） |
| 每键 PushKey 中位/p95 | 3.5ms / 6.5ms | 2.2ms / 3.8ms |
| 每键 Auto 候选 中位/p95 | 24.9ms / 76.9ms | 27.8ms / 79.7ms |
| 每键总边际（Push+Auto）中位/p95 | 29.2ms / 80.6ms | 30.4ms / 82.1ms |
| 退格+Fast 候选 中位/p95 | 1.5ms / 2.8ms | 1.5ms / 2.8ms |
| 整串重算基线每键中位（前 8 句） | 约 77ms | 约 78ms |

Auto 比 Full 少对 1 句（打分个数/差距截断的代价，策略扫描见
eval/results.md）；停顿走 Full 即恢复整句版数字。会话增量内存
峰值估算约 1.6MB（束假设+KV+分数缓存，不含词库/模型常驻）。

## 已知短板

1. **重排融合是新瓶颈**：池召回已到 84.4%/82.8%，但进了池没选对的
   还有 10 句；未进池的 10/11 句多为占位 LM 把金标准分打太低。
   把神经模型挪进束搜索（beam 内逐字打分）是下一步的大招。
2. **神经推理仍偏慢**：逐键 Auto 中位已压进 30ms 内（第六版分级策略），
   但 p95 仍约 80ms，离一帧（16ms）还有距离；剩余热点是共享链单位置
   点积，再压要汇编 SIMD、跨键前缀 KV 复用或减少候选数。
3. **中间状态无补全候选**：只给覆盖全部键位的整句假设，未打完的
   音节不做词补全/联想，UI 层需要时再加。
4. **无容错按键**：多按/漏按/邻键（Naimer 的 slip 模型）还没做，
   数字串对不上任何词时返回空。
5. **混合简拼不支持**：简拼只能整词简拼，不能「首字简拼+后面全拼」混打。
6. 多音字靠词库条目读音，词库没收的读音解不出来。
7. **紧凑词库文件偏大**：13.55MB（剥拼音 12.17MB）大于 YAML 源文件，
   模糊变体预展开的代价。查询时按需生成模糊变体可把文件压到
   约一半，但要复现变体截断/每键截断的行为等价，留作后续优化；
   磁盘体积对键盘扩展不是瓶颈，内存才是，已达标。

## 键盘界面（第七版）

nsgo v0.7.0 `RunKeyboard`（iOS 键盘扩展 / macOS IMK / Linux IBus
共用一套界面与逻辑），逻辑层 `internal/kbcore` 与 UI 解耦、带单测。

- 布局：候选栏（横向滚动、首选灰青高亮、点选逐词上屏、长按整句）
  + 数字串预览行 + 九宫格 3 行（标点/ABC/DEF、GHI/JKL/MNO、
  PQRS/TUV/WXYZ）+ 底行（地球键/123/空格/删除/回车）。
  标点键点按「，」长按「。；123 页是数字+常用标点。
  删除点按退一键、长按清组合串后连删。深色中性底，图标只用
  nsgo 自带 Lucide 线性图标 3 个（地球/删除/回车）。
- 按键先 Fast 候选上栏，停顿 280ms 后 Full 神经重排刷新
  （代次号+context 取消过期刷新）；空格上屏首选整句，
  标点先上屏首选再打符号，上文同步给神经模型。
- 容器应用（根目录 main.go）：启用步骤说明 + 测试输入框，深色。
- `nsgo.yaml`：id `com.lixining.t9ime`，键盘 id 默认派生
  `com.lixining.t9ime.keyboard`，language zh-Hans，
  open_access=false。nsgo 0.7.0 的 iOS MinimumOSVersion 固定
  15.0（工具写死，无配置项），满足 iOS 16 目标。
- 资源进包：`resources/lexicon.t9lx`（剥拼音段 12.17MB）+
  `resources/sentence-model.safetensors`（4.5MB）。nsgo 打包时
  resources/ 同时拷进主 app 与 Keyboard.appex；运行时优先按
  可执行文件旁 `resources/` 路径打开词库走 mmap 只读（不占堆），
  路径不可达时回退 `cx.ReadAsset` 读字节建引擎（堆多约 12MB，
  仍在键盘扩展上限内，但只作兜底）。引擎进程内单例、异步加载，
  界面先出、候选后到；加载失败时符号页/空格仍可用。
- 本机验证：go vet 全过；Linux 键盘与容器应用均可编译
  （各约 20MB，nsgo 运行时体积）；darwin/arm64 vet 过；
  `nsgo check -target linux_x64` 过；iOS 目标需 Mac+Xcode
  （cgo 外部链接），本 VM 编不了，留第八步云端。

## 下一步

按 PLAN.md 顺序（用户定：一步步来，最后交 iOS 16 IPA）：

1. **编译 IPA**（第八步，需用户批准推 GitHub 私有仓库）：
   草案在 `.github/workflows/ios-ipa.yml`（macos runner +
   `nsgo build -target ios` + 结构/plist 验收 + 上传 artifact），
   伪签名 entitlements 草案 `entitlements*.plist`（ldid 注入，
   主 app 与 appex 分开）。顺带验证 appex 内 resources 路径
   mmap 可用、真机内存与逐键延迟。
2. 更远：模型进解码搜索（治占位 LM 分数真低）、安卓 Kotlin 壳 +
   同一份 Go 核心、个人学习（选词频率/个人模糊混淆率，只调权重）。

## 文件清单

```
go.mod
internal/t9/channel.go    通道模型：T9 映射、模糊音替身、索引键生成
internal/t9/lexicon.go    词库后端接口、YAML 解析与旧索引构建（对照路径）
internal/t9/compact.go    紧凑词库读取（mmap/分块解压缓存/目录）
internal/t9/compact_build.go 紧凑词库离线编译
internal/t9/mmap_unix.go  mmap（linux/darwin/ios，标准库 syscall）
internal/t9/compact_test.go 紧凑格式往返/全量对拍测试
internal/t9/scorer.go     Scorer 接口 + 词频/字搭配占位实现
internal/t9/decoder.go    整句束搜索 + 贪心基线
internal/t9/neural.go     神经模型纯 Go 推理（safetensors/int8/Transformer）
internal/t9/neural_fast.go KV 会话 + 候选前缀树共享打分（第三版治速度）
internal/t9/neural_fast_test.go 快速路径对拍/会话/基准测试
internal/t9/rerank.go     门控重排与分数融合
internal/t9/session.go    逐键增量会话（第六版）
internal/t9/session_test.go 增量等价/退格/上屏/分级测试
cmd/keysim/main.go       逐键模拟与策略扫描（第六版）
main.go                  容器应用（启用说明+测试输入框，第七版）
cmd/keyboard/main.go     nsgo 键盘扩展界面（第七版）
internal/kbcore/         键盘纯逻辑层+单测（第七版）
nsgo.yaml                nsgo 工程配置（键盘声明/open_access=false）
resources/               进包资源（剥拼音词库12.17MB+模型4.5MB）
.github/workflows/ios-ipa.yml  第八步云端编译 IPA 草案（未推）
entitlements*.plist      伪签名 entitlements 草案
internal/t9/neural_test.go 神经分数快照/门控/基准测试
internal/t9/t9_test.go    单元测试（通道扣分/切分/束搜索/简拼）
cmd/t9ime/main.go         命令行 demo（含交互模式）
cmd/eval/main.go          评测工具
cmd/recall/main.go        召回诊断 + 参数扫描工具（第四版）
cmd/buildlex/main.go      离线编译紧凑词库（第五版）
cmd/benchlex/main.go      加载/堆/解码延迟对照测量（第五版）
internal/t9/decoder_recall_test.go 同尾变体召回回归测试
eval/sentences.txt        64 句评测集
eval/results.md           评测结果
data/base.dict.yaml       白霜拼音基础词库（GPL-3.0）
data/8105.dict.yaml       8105 单字表（GPL-3.0）
data/custom.txt           个人词库（暂空）
data/lexicon.t9lx         紧凑词库二进制（buildlex 产物，13.55MB）
data/sentence-model.safetensors  神经重排模型（Apache-2.0，4.5MB）
data/SOURCE.md            词库来源与许可证
```
