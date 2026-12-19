# 路线图（2026-12-18 用户定：一步步来，最后交 iOS 16 可装的 IPA）

用户原话：接下来的工作任务一步步来，这些都是有必要的。最后生成能在 iOS 16 运行、编译好的 IPA，他用高权限安装，能在系统键盘里看到即可。

## 已完成
1. 解码核心：λ·logP(text)+logP(keys|text)，beam 束搜索，模糊音只扣分，常用高频词（无台站术语）。精确 51.6% / 模糊 48.4%。
2. 神经重排：4.5MB int8 模型纯 Go 推理，常驻 4.6MB。精确 59.4% / 模糊 54.7%。
3. 治速度：前缀共享+KV缓存+点积优化，20 候选池约 1.0s → 约 59ms，分数不变。
4. 治召回：真凶是同尾词去重，句末不剪+同尾留 4 条+池 32+maxgap6。召回 84.4%/82.8%，首选 68.8%/67.2%。
5. 瘦词库：紧凑二进制（前置编码键+delta posting+分块 flate）+mmap 只读+有界块缓存。文件 13.6MB（剥拼音段约 12.3MB），加载约 3ms、堆增量约 1MB（解码后约 10MB），命中率/召回与第四版逐项一致，解码延迟同量级。旧 YAML 后端保留对照（-yaml）。
6. 逐键增量解码：Session 增量束与整串解码逐位等价（只补落到新末位的展开，退格重算末位束零快照），分级重排 Fast/Auto/Full，Auto 默认 gap2.5/至多打分8/4键起重排，Full 与整句版一致（68.8%/67.2%），Auto 最终首选 67.2%/65.6%。逐键总边际中位约 29/30ms（整串重算基线约 78ms）。

7. nsgo 键盘界面：RunKeyboard 九宫格+候选栏（点选逐词/长按整句/空格首选）、数字符号页、地球键/回车/长按连删，Fast 先行+停顿 Full 防抖；容器应用启用说明+测试框；深色极简，Lucide 线性图标 3 个（kubai 已弃用不用）。nsgo.yaml id com.lixining.t9ime、zh-Hans、open_access=false；nsgo 固定 MinimumOSVersion 15.0。资源 resources/（剥拼音词库 12.17MB+模型 4.5MB）进 appex，运行时 mmap 优先、ReadAsset 字节回退。Linux 双目标可编、nsgo check 过，iOS 待第八步（已完成：IPA 已编译，见 dist/fastnine.ipa，Release ipa-3）。

## 待做（按序）
8. 编译 IPA：nsgo iOS 构建需要 Mac+Xcode，本 VM 是 Linux。草案已备：.github/workflows/ios-ipa.yml（macos runner、nsgo build -target ios、结构/plist 验收、artifact 上传）+ entitlements*.plist 伪签名草案。需用户批准把代码推到他的 GitHub 私有仓库后触发；产出未签名/伪签名 IPA 高权限安装（TrollStore 类）。验收：Payload/*.app + PlugIns/Keyboard.appex、resources 进 appex、键盘扩展声明正确、MinimumOSVersion ≤16（nsgo 固定 15.0）。
9. 交付 IPA 文件 + 安装后在 设置→通用→键盘→键盘→添加新键盘 里选它的说明。

## 约束
- 模糊音永不关闭只扣分（前后鼻音核心场景）。
- 不加台站/领域术语，常用高频词靠词库词频。
- 原生、快速、简洁大于重运行库；图标只用 line 少数几个。
- 词库 GPL-3.0、模型 Apache-2.0，自用没问题，分发前再评估。

## 2026-12-19 真机修复 v0.1.1
- 症状：主 app 能开，切到九宫格键盘立刻切回英文（扩展被杀）。
- 根因（代码实锤）：cmd/keyboard view() 每次渲染都 ReadAsset 读词库 12MB+模型 4.5MB 并重复建引擎，与 SharedEngine 异步加载竞态，键盘扩展内存上限几十 MB，OOM 被 jetsam。plist/entitlements/签名核对无误（NSExtension 齐全、主 app 能开证明签名安装没问题）。
- 修复：删 view 内资产回退（引擎只走 SharedEngine 单飞+mmap）；SetMemoryLimit 40MB+GC 50%；词库块缓存 8MB→2MB、info 缓存减半；SetEngine 防重复注入；候选栏显示引擎错误原文；CI 改 -release 构建并删主 app 内重复 resources（包 39MB→23.5MB）；版本 0.1.1。
- 新 IPA：dist/fastnine.ipa，24,699,504 字节，sha256 cce7d07bfaeeea70ee71ddd49f76c931d5ea746be512a1af9382844cadea007e，Release ipa-4，Actions run 50436411558 success，已传 hebebook 桌面。待真机验证键盘能弹出。

## 2026-12-19 键盘真机仍弹回：诊断版切分
- 0.1.1（删 ReadAsset 重复加载+内存上限）真机仍切过去弹回英文，界面完全不出；用户删旧 app 重装仍死。主 app 能开。
- 复核：appex arm64、LC_MAIN 入口为 NSExtensionMain stub、plist 主类 NSGoKeyboardController 与 nsgo v0.7.0 运行时注册名一致、entitlements 已注入 appex 二进制、最低 iOS 15。无确凿签名/plist 错误。
- 嫌疑排序：①引擎加载在首帧前崩/OOM（mmap/模型解析/SetMemoryLimit 下 GC）②appex 启动层（伪签名 entitlements TEAMID 占位、缺 _CodeSignature、RequestsOpenAccess=false 沙箱下 Go/purego 初始化）。
- 0.1.2 诊断版：-X main.diagMode=1，不建控制器不加载引擎，appex 不带词库/模型，候选栏写死「诊断版 v0.1.2-diag」；正式版候选栏显示 v0.1.2。CI 双包（run 5，Release ipa-5），diag 传桌面 fastnine-diag.ipa，正式版 fastnine.ipa 保留。
- 判读：diag 能弹出=引擎问题，下一步延迟加载/分段加载；diag 仍弹回=扩展/签名/运行时层，下一步试 entitlements 变体与 open_access。

## 2026-12-19 A/B/C 变体切分
诊断版真机仍不出界面，死在 appex 启动/签名/运行时层。出三变体（诊断内容，独立 bundle id/键盘名）：
A=open_access，B=codesign ad-hoc+_CodeSignature，C=entitlements 规范化无 TEAMID。
Actions run 50438873931 成功，Release ipa-6，三包已传 hebebook 桌面待用户逐个试。

## 2026-12-19 路线变更：原生 Swift 壳 v0.2.0
- A/B/C 三变体真机全不出键盘（用户巨魔安装，主 app 能开）。结论：nsgo 键盘运行时在 appex 里起不来——其 principal class 靠 Go init 阻塞等 RunKeyboard 后 purego 动态注册（核 v0.7.0 源码 keyboardext.go/ioskeyboard.go），无一改就活的确凿修法，果断换壳。
- 新架构：ios/keyboard Swift UIInputViewController（九宫格/候选栏/符号页/长按删除/地球键，深色灰青）；ios/app 极简容器；ios/bridge 把 kbcore 编 c-archive，JSON 接口+上屏动作回传，Swift 串行队列调用、主队列应用；词库/模型进 appex bundle，Bundle 路径传核心 mmap；引擎后台加载界面先出，加载中按键排队重放，候选栏显示状态/错误。
- CI：workflow 改原生组装（ci/build_native.py：go c-archive ios/arm64 + swiftc -application-extension -e _NSExtensionMain + plist + ldid 变体 C entitlements），不再跑 nsgo build/诊断/变体。版本 0.2.0，bundle id 不变覆盖旧版；手机上 A/B/C 诊断键盘可删。
- 本地验证：bridge linux c-archive + C harness 实测 54624264 首选「经常」，go vet/test 过。Swift 壳只能 CI 编译+真机验。
