# 路线图（2026-12-18 用户定：一步步来，最后交 iOS 16 可装的 IPA）

用户原话：接下来的工作任务一步步来，这些都是有必要的。最后生成能在 iOS 16 运行、编译好的 IPA，他用高权限安装，能在系统键盘里看到即可。

## 已完成
1. 解码核心：λ·logP(text)+logP(keys|text)，beam 束搜索，模糊音只扣分，常用高频词（无台站术语）。精确 51.6% / 模糊 48.4%。
2. 神经重排：4.5MB int8 模型纯 Go 推理，常驻 4.6MB。精确 59.4% / 模糊 54.7%。
3. 治速度：前缀共享+KV缓存+点积优化，20 候选池约 1.0s → 约 59ms，分数不变。
4. 治召回：真凶是同尾词去重，句末不剪+同尾留 4 条+池 32+maxgap6。召回 84.4%/82.8%，首选 68.8%/67.2%。
5. 瘦词库：紧凑二进制（前置编码键+delta posting+分块 flate）+mmap 只读+有界块缓存。文件 13.6MB（剥拼音段约 12.3MB），加载约 3ms、堆增量约 1MB（解码后约 10MB），命中率/召回与第四版逐项一致，解码延迟同量级。旧 YAML 后端保留对照（-yaml）。
6. 逐键增量解码：Session 增量束与整串解码逐位等价（只补落到新末位的展开，退格重算末位束零快照），分级重排 Fast/Auto/Full，Auto 默认 gap2.5/至多打分8/4键起重排，Full 与整句版一致（68.8%/67.2%），Auto 最终首选 67.2%/65.6%。逐键总边际中位约 29/30ms（整串重算基线约 78ms）。

7. nsgo 键盘界面：RunKeyboard 九宫格+候选栏（点选逐词/长按整句/空格首选）、数字符号页、地球键/回车/长按连删，Fast 先行+停顿 Full 防抖；容器应用启用说明+测试框；深色极简，Lucide 线性图标 3 个（kubai 已弃用不用）。nsgo.yaml id com.lixining.t9ime、zh-Hans、open_access=false；nsgo 固定 MinimumOSVersion 15.0。资源 resources/（剥拼音词库 12.17MB+模型 4.5MB）进 appex，运行时 mmap 优先、ReadAsset 字节回退。Linux 双目标可编、nsgo check 过，iOS 待第八步。

## 待做（按序）
8. 编译 IPA：nsgo iOS 构建需要 Mac+Xcode，本 VM 是 Linux。草案已备：.github/workflows/ios-ipa.yml（macos runner、nsgo build -target ios、结构/plist 验收、artifact 上传）+ entitlements*.plist 伪签名草案。需用户批准把代码推到他的 GitHub 私有仓库后触发；产出未签名/伪签名 IPA 高权限安装（TrollStore 类）。验收：Payload/*.app + PlugIns/Keyboard.appex、resources 进 appex、键盘扩展声明正确、MinimumOSVersion ≤16（nsgo 固定 15.0）。
9. 交付 IPA 文件 + 安装后在 设置→通用→键盘→键盘→添加新键盘 里选它的说明。

## 约束
- 模糊音永不关闭只扣分（前后鼻音核心场景）。
- 不加台站/领域术语，常用高频词靠词库词频。
- 原生、快速、简洁大于重运行库；图标只用 line 少数几个。
- 词库 GPL-3.0、模型 Apache-2.0，自用没问题，分发前再评估。
