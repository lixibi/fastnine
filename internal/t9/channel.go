package t9

import "strings"

// ChannelConfig 通道模型 P(keys|text) 的扣分配置（对数域，越大扣得越多）。
// 模糊音永远允许，只是扣分——这是为前后鼻音不分的用户定的规矩，不能关。
type ChannelConfig struct {
	NasalFinalPenalty float64 // in/ing、an/ang、en/eng、ian/iang、uan/uang
	InitialPenalty    float64 // zh/z、ch/c、sh/s、n/l
	FHPenalty         float64 // f/h
	JianpinBase       float64 // 简拼基础扣分
	JianpinPerChar    float64 // 简拼每字再扣
	MaxFuzzySyllables int     // 一个词最多几个音节走模糊匹配
	MaxVariants       int     // 一个词最多生成几个模糊变体键
}

func DefaultChannelConfig() ChannelConfig {
	return ChannelConfig{
		NasalFinalPenalty: 1.0,
		InitialPenalty:    1.4,
		FHPenalty:         1.8,
		JianpinBase:       2.0,
		JianpinPerChar:    0.5,
		MaxFuzzySyllables: 3,
		MaxVariants:       16,
	}
}

// T9Digit 字母 -> 九宫格数字。
func T9Digit(c byte) byte {
	switch {
	case c >= 'a' && c <= 'c':
		return '2'
	case c >= 'd' && c <= 'f':
		return '3'
	case c >= 'g' && c <= 'i':
		return '4'
	case c >= 'j' && c <= 'l':
		return '5'
	case c >= 'm' && c <= 'o':
		return '6'
	case c >= 'p' && c <= 's':
		return '7'
	case c >= 't' && c <= 'v':
		return '8'
	case c >= 'w' && c <= 'z':
		return '9'
	}
	return 0
}

// PinyinToT9 一个音节的拼音 -> T9 数字串。
func PinyinToT9(syllable string) string {
	b := make([]byte, 0, len(syllable))
	for i := 0; i < len(syllable); i++ {
		if d := T9Digit(syllable[i]); d != 0 {
			b = append(b, d)
		}
	}
	return string(b)
}

// SyllablesToT9 多音节拼音 -> T9 数字串（精确匹配键）。
func SyllablesToT9(syllables []string) string {
	var sb strings.Builder
	for _, s := range syllables {
		sb.WriteString(PinyinToT9(s))
	}
	return sb.String()
}

// JianpinToT9 简拼键：每字只取声母首字母对应的数字。
func JianpinToT9(syllables []string) string {
	b := make([]byte, 0, len(syllables))
	for _, s := range syllables {
		if len(s) > 0 {
			if d := T9Digit(s[0]); d != 0 {
				b = append(b, d)
			}
		}
	}
	return string(b)
}

type syllableAlt struct {
	syllable string
	penalty  float64
}

// fuzzyFinals 前后鼻音韵母互换（长后缀优先匹配）。
var fuzzyFinals = [][2]string{
	{"iang", "ian"},
	{"uang", "uan"},
	{"ang", "an"},
	{"eng", "en"},
	{"ing", "in"},
}

// fuzzyInitials 声母互换。
var fuzzyInitials = [][2]string{
	{"zh", "z"},
	{"ch", "c"},
	{"sh", "s"},
	{"n", "l"},
	{"f", "h"},
}

// SyllableAlternates 返回一个音节的模糊音替身（不含自身）。
// 一个音节可以同时换声母和韵母，如 zhang -> zan。
func (cfg ChannelConfig) SyllableAlternates(syllable string) []syllableAlt {
	type part struct {
		text    string
		penalty float64
	}
	initials := []part{{"", 0}}
	rest := syllable
	for _, pair := range fuzzyInitials {
		for _, dir := range [2]int{0, 1} {
			from, to := pair[dir], pair[1-dir]
			if strings.HasPrefix(syllable, from) {
				// z 开头但其实是 zh 的，不要再按 z->zh 处理
				if from == "z" && strings.HasPrefix(syllable, "zh") {
					continue
				}
				if from == "c" && strings.HasPrefix(syllable, "ch") {
					continue
				}
				if from == "s" && strings.HasPrefix(syllable, "sh") {
					continue
				}
				pen := cfg.InitialPenalty
				if from == "f" || from == "h" {
					pen = cfg.FHPenalty
				}
				initials = append(initials, part{to + "\x00" + from, pen})
				rest = syllable[len(from):]
				_ = rest
			}
		}
	}
	// 上面的 initials 编码："" 表示不换；"to\x00from" 表示把前缀 from 换成 to。
	var out []syllableAlt
	seen := map[string]bool{syllable: true}
	for _, ini := range initials {
		base := syllable
		if ini.text != "" {
			kv := strings.SplitN(ini.text, "\x00", 2)
			base = kv[0] + syllable[len(kv[1]):]
		}
		// 不换韵母
		if ini.text != "" && !seen[base] {
			seen[base] = true
			out = append(out, syllableAlt{base, ini.penalty})
		}
		// 换韵母
		for _, pair := range fuzzyFinals {
			for _, dir := range [2]int{0, 1} {
				from, to := pair[dir], pair[1-dir]
				if strings.HasSuffix(base, from) {
					alt := base[:len(base)-len(from)] + to
					if !seen[alt] {
						seen[alt] = true
						out = append(out, syllableAlt{alt, ini.penalty + cfg.NasalFinalPenalty})
					}
					break // 一个音节只命中一组韵母
				}
			}
		}
	}
	return out
}

// KeyVariant 一个词在索引里的一个键：数字串 + 通道扣分。
type KeyVariant struct {
	Digits  string
	Penalty float64 // 0 = 精确匹配
	Kind    string  // exact / fuzzy / jianpin
}

// KeyVariants 生成一个词的全部索引键：精确键、模糊音变体键、简拼键。
// 模糊变体按扣分从小到大截断，避免索引爆炸。
func (cfg ChannelConfig) KeyVariants(syllables []string) []KeyVariant {
	exact := SyllablesToT9(syllables)
	variants := []KeyVariant{{Digits: exact, Penalty: 0, Kind: "exact"}}

	// 逐音节展开模糊替身（组合数封顶）
	type partial struct {
		digits  string
		penalty float64
		fuzzy   int
	}
	partials := []partial{{"", 0, 0}}
	for _, syl := range syllables {
		alts := cfg.SyllableAlternates(syl)
		var next []partial
		for _, p := range partials {
			next = append(next, partial{p.digits + PinyinToT9(syl), p.penalty, p.fuzzy})
			if p.fuzzy < cfg.MaxFuzzySyllables {
				for _, alt := range alts {
					next = append(next, partial{p.digits + PinyinToT9(alt.syllable), p.penalty + alt.penalty, p.fuzzy + 1})
				}
			}
		}
		partials = next
		if len(partials) > 256 {
			partials = partials[:256]
		}
	}
	seen := map[string]float64{exact: 0}
	var fuzzy []KeyVariant
	for _, p := range partials {
		if p.fuzzy == 0 {
			continue
		}
		if old, ok := seen[p.digits]; ok && old <= p.penalty {
			continue
		}
		seen[p.digits] = p.penalty
		fuzzy = append(fuzzy, KeyVariant{Digits: p.digits, Penalty: p.penalty, Kind: "fuzzy"})
	}
	sortVariants(fuzzy)
	if len(fuzzy) > cfg.MaxVariants {
		fuzzy = fuzzy[:cfg.MaxVariants]
	}
	variants = append(variants, fuzzy...)

	if len(syllables) >= 2 {
		jp := JianpinToT9(syllables)
		if _, ok := seen[jp]; !ok {
			variants = append(variants, KeyVariant{
				Digits:  jp,
				Penalty: cfg.JianpinBase + cfg.JianpinPerChar*float64(len(syllables)),
				Kind:    "jianpin",
			})
		}
	}
	return variants
}

func sortVariants(vs []KeyVariant) {
	for i := 1; i < len(vs); i++ {
		for j := i; j > 0 && vs[j].Penalty < vs[j-1].Penalty; j-- {
			vs[j], vs[j-1] = vs[j-1], vs[j]
		}
	}
}
