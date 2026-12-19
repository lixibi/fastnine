# 数据来源与许可证

- `base.dict.yaml`、`8105.dict.yaml`：来自白霜拼音 rime-frost
  （https://github.com/gaboolic/rime-frost，master 分支 `cn_dicts/`），
  2026-12-18 下载。仓库许可证 **GPL-3.0**。
  - `base.dict.yaml`：基础词库（词/拼音/权重），原始约 36.6 万行。
  - `8105.dict.yaml`：《通用规范汉字表》8105 单字（字/拼音/字频），约 8.5 千行。
  - 文件头注释里另有各子词库的原始出处（华宇野风、清华 THUOCL、
    腾讯词向量、北语字频表等），以原文件头为准。
- `custom.txt`：个人词库，暂空；常用高频词靠白霜词库自带词频。

注意：GPL-3.0 是传染性许可证。原型自用没问题；若以后要分发
（上架 App Store 等），需要评估词库数据的许可证影响，
或换成宽松许可证词库 / 自建词库。解码核心代码与词库数据是分离的，
换词库不用改代码。

## 神经重排模型

- `sentence-model.safetensors`：houko/pinyin-ime-reranker-4M，
  2026-12-18 从 GitHub metasequoiaime/chinese-ime-lm 的 release
  `model-v1` 下载（HF 仓库只有模型卡，权重文件在该 release）。
  大小 4,486,280 字节，sha256
  `86ac529510cb3b4968a5e6ade83ec8080f5b34a0a681e75c362accbbd387d1c1`
  （与模型卡公布值一致）。
- 权重许可证 **Apache-2.0**（与上游仓库整体 GPL-3.0 不同，
  以文件内 `__metadata__.license` 为准）。
- 语料署名（再分发必须保留，原文在权重 `__metadata__.attribution`）：
  Trained on the Chinese portion of C4 (ODC-BY,
  https://huggingface.co/datasets/allenai/c4) and LCCC (MIT,
  https://github.com/thu-coai/CDial-GPT).
- 推理代码为本项目按上游 `docs/format.md` 用 Go 重新实现，
  未运行上游任何代码；参考实现（Rust，Apache-2.0）只读未跑。
