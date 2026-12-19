// buildlex 离线编译紧凑词库：YAML 词库 -> data/lexicon.t9lx。
// 键盘运行时只带这个二进制文件（mmap 只读），不带 YAML、不建 map 索引。
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"t9ime/internal/t9"
)

func main() {
	dataDir := flag.String("data", "data", "词库目录")
	out := flag.String("out", "", "输出路径（默认 <data>/lexicon.t9lx）")
	syllables := flag.Bool("syllables", true, "带拼音段（评测转拼音需要；键盘版可关，省约 1.2MB）")
	flag.Parse()

	outPath := *out
	if outPath == "" {
		outPath = *dataDir + "/lexicon.t9lx"
	}
	opts := t9.DefaultLoadOptions()
	opts.CustomPath = *dataDir + "/custom.txt"
	t0 := time.Now()
	stats, err := t9.BuildCompactLexiconFile(
		[]string{*dataDir + "/base.dict.yaml"},
		[]string{*dataDir + "/8105.dict.yaml"},
		opts, *syllables, outPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "构建失败:", err)
		os.Exit(1)
	}
	fmt.Printf("词条 %d，索引键 %d，posting %d，拼音段 %v，构建 %v\n",
		stats.EntryCount, stats.KeyCount, stats.PostingCount, *syllables,
		time.Since(t0).Round(time.Millisecond))
	for _, s := range stats.Sections {
		fmt.Printf("  %-12s 原始 %8d  压缩 %8d\n", s.Name, s.Raw, s.Compressed)
	}
	fmt.Printf("%s 共 %.2f MB\n", outPath, float64(stats.FileSize)/(1<<20))
}
