package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBase58Encode(t *testing.T) {
	tests := []struct {
		name  string
		input []byte
		want  string
	}{
		{
			name:  "leading zero bytes",
			input: []byte{0, 0, 1},
			want:  "112",
		},
		{
			name:  "hello world",
			input: []byte("Hello World"),
			want:  "JxF12TrwUP45BMd",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := base58Encode(tt.input); got != tt.want {
				t.Fatalf("base58Encode() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCompileRuleSpec(t *testing.T) {
	tests := []struct {
		spec    string
		address string
		want    bool
	}{
		{spec: "prefix=Taco", address: "Taco123", want: true},
		{spec: "suffix=888", address: "ABC888", want: true},
		{spec: "contains=jup", address: "xxjupxx", want: true},
		{spec: "contains_all=vip,88", address: "abcvipxyz88", want: true},
		{spec: "prefix_any=Taco,jup", address: "jupABC", want: true},
		{spec: "suffix_any=888,999", address: "abc999", want: true},
		{spec: "contains_any=taco,jup", address: "xxtacoxx", want: true},
		{spec: "repeat=4", address: "ab1111cd", want: true},
		{spec: "repeat_groups=3", address: "AAA111bbbxyz", want: true},
		{spec: "prefix_repeat=4", address: "1111abcd", want: true},
		{spec: "suffix_repeat=4", address: "abcdZZZZ", want: true},
		{spec: "unique_max=3", address: "aaabbbccc", want: true},
		{spec: "unique_exact=3", address: "aaabbbccc", want: true},
		{spec: "mirror=3", address: "abcXYZabc", want: true},
		{spec: "double_pair=3", address: "AA11zzx", want: true},
		{spec: "block_repeat=2:3", address: "zzABABABx", want: true},
		{spec: "regex=^(11|22)", address: "22abcdef", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.spec, func(t *testing.T) {
			rule, err := compileRuleSpec(tt.spec, false)
			if err != nil {
				t.Fatalf("compileRuleSpec() error = %v", err)
			}
			if got := rule.match(tt.address); got != tt.want {
				t.Fatalf("rule %q match(%q) = %v, want %v", tt.spec, tt.address, got, tt.want)
			}
		})
	}
}

func TestMatchRulesModes(t *testing.T) {
	rules := []compiledRule{
		{label: "prefix=Taco", match: func(s string) bool { return strings.HasPrefix(s, "Taco") }},
		{label: "suffix=888", match: func(s string) bool { return strings.HasSuffix(s, "888") }},
	}

	gotAll := matchRules("Taco888", rules, "all")
	if len(gotAll) != 2 {
		t.Fatalf("matchRules(all) matched %d rules, want 2", len(gotAll))
	}

	gotAny := matchRules("Taco777", rules, "any")
	if len(gotAny) != 1 || gotAny[0] != "prefix=Taco" {
		t.Fatalf("matchRules(any) = %v, want [prefix=Taco]", gotAny)
	}

	if gotNone := matchRules("abc", rules, "any"); gotNone != nil {
		t.Fatalf("matchRules(any) = %v, want nil", gotNone)
	}
}

func TestReadRuleFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rules.txt")
	content := "# comment\nprefix=Taco\n\nsuffix=888\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}

	specs, err := readRuleFile(path)
	if err != nil {
		t.Fatalf("readRuleFile() error = %v", err)
	}
	if len(specs) != 2 || specs[0] != "prefix=Taco" || specs[1] != "suffix=888" {
		t.Fatalf("readRuleFile() = %v, want two parsed rules", specs)
	}
}

func TestBuildRuleGroupsBuiltins(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alpha.rules"), []byte("prefix=111\n"), 0o600); err != nil {
		t.Fatalf("os.WriteFile(alpha) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "beta.rules"), []byte("suffix=999\n"), 0o600); err != nil {
		t.Fatalf("os.WriteFile(beta) error = %v", err)
	}

	cfg := config{
		builtinDir: dir,
		outDir:     filepath.Join(dir, "out"),
	}

	groups, err := buildRuleGroups(cfg)
	if err != nil {
		t.Fatalf("buildRuleGroups() error = %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("buildRuleGroups() len = %d, want 2", len(groups))
	}
	if groups[0].name != "alpha" || groups[0].matchMode != "any" {
		t.Fatalf("unexpected first group: %+v", groups[0])
	}
	if groups[1].name != "beta" || groups[1].matchMode != "any" {
		t.Fatalf("unexpected second group: %+v", groups[1])
	}
}

func TestMatchGroups(t *testing.T) {
	groups := []ruleGroup{
		{
			name:      "first",
			matchMode: "any",
			rules: []compiledRule{
				{label: "prefix=ABC", match: func(s string) bool { return strings.HasPrefix(s, "ABC") }},
			},
		},
		{
			name:      "second",
			matchMode: "any",
			rules: []compiledRule{
				{label: "suffix=999", match: func(s string) bool { return strings.HasSuffix(s, "999") }},
			},
		},
	}

	hits := matchGroups("ABCxxx999", groups)
	if len(hits) != 2 {
		t.Fatalf("matchGroups() len = %d, want 2", len(hits))
	}
}

func TestCalculateScore(t *testing.T) {
	hits := []groupHit{
		{
			groupName: "mixed",
			matched:   []string{"double_pair=3", "contains_any=taco,jup,ray,pump"},
		},
		{
			groupName: "words",
			matched:   []string{"contains_any=taco,jup,ray,pump,gem,cat,safe,max"},
		},
	}

	score := calculateScore("TacoTTTT88", hits)
	if score.Value <= 0 {
		t.Fatalf("calculateScore() value = %d, want > 0", score.Value)
	}
	if score.Grade == "" || score.DirName == "" {
		t.Fatalf("calculateScore() grade info missing: %+v", score)
	}
	if score.Stats.MatchedGroups != 2 {
		t.Fatalf("calculateScore() matched groups = %d, want 2", score.Stats.MatchedGroups)
	}
}

func TestClassifyScore(t *testing.T) {
	tests := []struct {
		score   int
		grade   string
		dirName string
	}{
		{score: 320, grade: "SSS", dirName: "sss"},
		{score: 250, grade: "SS", dirName: "ss"},
		{score: 190, grade: "S", dirName: "s"},
		{score: 150, grade: "A", dirName: "a"},
		{score: 120, grade: "B", dirName: "b"},
		{score: 90, grade: "C", dirName: "c"},
		{score: 65, grade: "D", dirName: "d"},
		{score: 10, grade: "E", dirName: "e"},
	}

	for _, tt := range tests {
		t.Run(tt.grade, func(t *testing.T) {
			grade, dirName := classifyScore(tt.score)
			if grade != tt.grade || dirName != tt.dirName {
				t.Fatalf("classifyScore(%d) = (%s, %s), want (%s, %s)", tt.score, grade, dirName, tt.grade, tt.dirName)
			}
		})
	}
}

func TestExponentialBonus(t *testing.T) {
	tests := []struct {
		name      string
		level     int
		threshold int
		base      int
		want      int
	}{
		{name: "below threshold", level: 2, threshold: 3, base: 30, want: 0},
		{name: "at threshold", level: 3, threshold: 3, base: 30, want: 30},
		{name: "one step above", level: 4, threshold: 3, base: 30, want: 60},
		{name: "two steps above", level: 5, threshold: 3, base: 30, want: 120},
		{name: "prefix repeat curve", level: 4, threshold: 2, base: 12, want: 48},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := exponentialBonus(tt.level, tt.threshold, tt.base); got != tt.want {
				t.Fatalf("exponentialBonus(%d, %d, %d) = %d, want %d", tt.level, tt.threshold, tt.base, got, tt.want)
			}
		})
	}
}

func TestEdgeRepeatBonus(t *testing.T) {
	tests := []struct {
		prefix int
		suffix int
		want   int
	}{
		{prefix: 1, suffix: 4, want: 0},
		{prefix: 2, suffix: 2, want: 0},
		{prefix: 2, suffix: 3, want: 6},
		{prefix: 2, suffix: 4, want: 12},
		{prefix: 3, suffix: 4, want: 18},
		{prefix: 4, suffix: 4, want: 24},
	}

	for _, tt := range tests {
		if got := edgeRepeatBonus(tt.prefix, tt.suffix); got != tt.want {
			t.Fatalf("edgeRepeatBonus(%d, %d) = %d, want %d", tt.prefix, tt.suffix, got, tt.want)
		}
	}
}

func TestDoublePairBonusBackToLinear(t *testing.T) {
	hits := []groupHit{
		{
			groupName: "repeats",
			matched:   []string{"double_pair=3"},
		},
	}

	score := calculateScore("AB11CD22EF33GH", hits)
	found := false
	for _, reason := range score.Reasons {
		if reason == "双连字符 3 组 (+9)" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("double pair bonus should be linear again, reasons = %v", score.Reasons)
	}
}

func TestMatchedPatternBonusBoostsWordsAndStructures(t *testing.T) {
	hits := []groupHit{
		{
			groupName: "words",
			matched: []string{
				"prefix_any=vip,pro,max",
				"suffix_any=88,888,666",
				"contains_all=vip,88",
			},
		},
		{
			groupName: "structures",
			matched: []string{
				"repeat_groups=3",
				"unique_exact=5",
				"block_repeat=2:3",
			},
		},
	}

	got, _ := matchedPatternBonus(hits)
	want := 30 + 30 + 30 + 18 + 14 + 22
	if got != want {
		t.Fatalf("matchedPatternBonus() = %d, want %d", got, want)
	}
}

func TestLongestRepeatUsesSameCurveAsPrefixSuffix(t *testing.T) {
	hits := []groupHit{
		{
			groupName: "repeats",
			matched:   []string{"repeat=5"},
		},
	}

	score := calculateScore("ABCD11111EFGH", hits)
	found := false
	for _, reason := range score.Reasons {
		if reason == "最长连续重复 5 (+48)" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("longest repeat should use exponential prefix/suffix curve, reasons = %v", score.Reasons)
	}
}

func TestPrefixSuffixCombinedBonus(t *testing.T) {
	hits := []groupHit{
		{
			groupName: "mixed",
			matched:   []string{"suffix_repeat=4"},
		},
	}

	score := calculateScore("99fxyj2GAMtQUnk2TWpdNaizfuwV7yf5Hch6gXoyxxxx", hits)
	found := false
	for _, reason := range score.Reasons {
		if reason == "前后缀重复合计 6 (+12)" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("prefix/suffix combo bonus missing, reasons = %v", score.Reasons)
	}
}

func TestShouldSaveGrade(t *testing.T) {
	if !shouldSaveGrade("A", "A") {
		t.Fatal("A should be saved when min grade is A")
	}
	if !shouldSaveGrade("SS", "A") {
		t.Fatal("SS should be saved when min grade is A")
	}
	if shouldSaveGrade("B", "A") {
		t.Fatal("B should not be saved when min grade is A")
	}
	if !shouldSaveGrade("C", "D") {
		t.Fatal("C should be saved when min grade is D")
	}
	if !shouldSaveGrade("D", "D") {
		t.Fatal("D should be saved when min grade is D")
	}
	if shouldSaveGrade("E", "D") {
		t.Fatal("E should not be saved when min grade is D")
	}
	if shouldSaveGrade("C", "B") {
		t.Fatal("C should not be saved when min grade is B")
	}
}

func TestExtractWordBuckets(t *testing.T) {
	hits := []groupHit{
		{
			groupName: "words",
			matched: []string{
				"contains_any=duan,vip,svip,super",
				"suffix_any=duan,vip,svip,super,88,888,666,999",
			},
		},
		{
			groupName: "mixed",
			matched:   []string{"repeat=4"},
		},
	}

	got := extractWordBuckets("abcvipxyz88", hits, false)
	want := []string{"88", "vip"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("extractWordBuckets() = %v, want %v", got, want)
	}
}

func TestPrepareOutputDirsAndSaveArtifacts(t *testing.T) {
	dir := t.TempDir()
	if err := prepareOutputDirs(dir); err != nil {
		t.Fatalf("prepareOutputDirs() error = %v", err)
	}

	item := result{
		address:     "vipExample88",
		private:     make([]byte, 64),
		wordBuckets: []string{"88", "vip"},
		hits: []groupHit{
			{groupName: "mixed", matched: []string{"double_pair=3"}},
			{groupName: "words", matched: []string{"contains_any=duan,vip,svip,super", "suffix_any=duan,vip,svip,super,88,888,666,999"}},
		},
		score: scoreInfo{
			Value:   88,
			Grade:   "A",
			DirName: "a",
		},
	}

	paths, err := saveArtifacts(dir, item)
	if err != nil {
		t.Fatalf("saveArtifacts() error = %v", err)
	}
	if _, err := os.Stat(paths.keypairPath); err != nil {
		t.Fatalf("keypair output missing: %v", err)
	}
	if _, err := os.Stat(paths.metaPath); err != nil {
		t.Fatalf("meta output missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "words", "vip", item.address+".json")); err != nil {
		t.Fatalf("word bucket output missing for vip: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "words", "88", item.address+".meta.json")); err != nil {
		t.Fatalf("word bucket meta missing for 88: %v", err)
	}
}

func TestLeaderboardKeepsTopLimit(t *testing.T) {
	board := &leaderboard{limit: 3}

	add := func(address string, score int) {
		board.addResult(result{
			address: address,
			private: make([]byte, 64),
			score:   scoreInfo{Value: score},
			hits: []groupHit{
				{groupName: "mixed", matched: []string{"repeat=4"}},
			},
		}, "")
	}

	add("addr-1", 120)
	add("addr-2", 260)
	add("addr-3", 80)
	add("addr-4", 500)

	if len(board.entries) != 3 {
		t.Fatalf("leaderboard size = %d, want 3", len(board.entries))
	}
	if board.entries[0].Address != "addr-4" || board.entries[1].Address != "addr-2" || board.entries[2].Address != "addr-1" {
		t.Fatalf("unexpected leaderboard order: %+v", board.entries)
	}
}

func TestLeaderboardTieBreaksByAddress(t *testing.T) {
	board := &leaderboard{limit: 4}

	add := func(address string, score int, filePath string) {
		board.addResult(result{
			address: address,
			private: make([]byte, 64),
			score:   scoreInfo{Value: score},
		}, filePath)
	}

	add("bbb", 220, filepath.Join("out", "bbb.json"))
	add("aaa", 220, "")
	add("ccc", 220, filepath.Join("out", "ccc.json"))

	if len(board.entries) != 3 {
		t.Fatalf("leaderboard size = %d, want 3", len(board.entries))
	}
	if board.entries[0].Address != "aaa" || board.entries[1].Address != "bbb" || board.entries[2].Address != "ccc" {
		t.Fatalf("unexpected tie order: %+v", board.entries)
	}
}

func TestLeaderboardLoadAndSave(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "leaderboard.json")
	board := &leaderboard{limit: 2}

	board.addResult(result{
		address: "vipExample88",
		private: make([]byte, 64),
		score:   scoreInfo{Value: 220},
	}, filepath.Join(dir, "s", "vipExample88.json"))

	if err := saveLeaderboard(path, board); err != nil {
		t.Fatalf("saveLeaderboard() error = %v", err)
	}

	loaded, err := loadLeaderboard(path, 2)
	if err != nil {
		t.Fatalf("loadLeaderboard() error = %v", err)
	}
	if len(loaded.entries) != 1 {
		t.Fatalf("loaded leaderboard size = %d, want 1", len(loaded.entries))
	}
	if loaded.entries[0].Address != "vipExample88" {
		t.Fatalf("loaded leaderboard address = %s, want vipExample88", loaded.entries[0].Address)
	}
	if loaded.entries[0].Score != 220 {
		t.Fatalf("loaded leaderboard score = %d, want 220", loaded.entries[0].Score)
	}
	if loaded.entries[0].FilePath != filepath.Join(dir, "s", "vipExample88.json") {
		t.Fatalf("loaded leaderboard file path = %s", loaded.entries[0].FilePath)
	}
}

func TestLoadLegacyLeaderboard(t *testing.T) {
	dir := t.TempDir()
	legacyDir := filepath.Join(dir, "a")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("os.MkdirAll() error = %v", err)
	}
	legacyKeypair := filepath.Join(legacyDir, "legacyAddr.json")
	if err := os.WriteFile(legacyKeypair, []byte("[]"), 0o600); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}

	content := `{
  "updated_at": "2026-01-01T00:00:00Z",
  "limit": 1000,
  "entries": [
    {
      "address": "legacyAddr",
      "score": {
        "value": 123,
        "grade": "A",
        "dir_name": "a"
      }
    }
  ]
}`
	path := filepath.Join(dir, "leaderboard.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}

	loaded, err := loadLeaderboard(path, 1000)
	if err != nil {
		t.Fatalf("loadLeaderboard() error = %v", err)
	}
	if len(loaded.entries) != 1 {
		t.Fatalf("loaded leaderboard size = %d, want 1", len(loaded.entries))
	}
	if loaded.entries[0].Score != 123 {
		t.Fatalf("legacy leaderboard score = %d, want 123", loaded.entries[0].Score)
	}
	if loaded.entries[0].FilePath != legacyKeypair {
		t.Fatalf("legacy leaderboard file path = %s, want %s", loaded.entries[0].FilePath, legacyKeypair)
	}
}

func TestHelpers(t *testing.T) {
	if got := maxRepeat("abcddddd12"); got != 5 {
		t.Fatalf("maxRepeat() = %d, want 5", got)
	}
	if !hasPrefixRepeat("1111abc", 4) {
		t.Fatal("hasPrefixRepeat() = false, want true")
	}
	if !hasSuffixRepeat("abcZZZZ", 4) {
		t.Fatal("hasSuffixRepeat() = false, want true")
	}
	if !hasUniqueMax("aaabbb", 2) {
		t.Fatal("hasUniqueMax() = false, want true")
	}
	if !hasMirror("abcXYZabc", 3) {
		t.Fatal("hasMirror() = false, want true")
	}
	if got := countDoublePairs("AA11zzx"); got != 3 {
		t.Fatalf("countDoublePairs() = %d, want 3", got)
	}
	if got := countRepeatGroups("AAA111bbbxyz"); got != 3 {
		t.Fatalf("countRepeatGroups() = %d, want 3", got)
	}
	if !hasBlockRepeat("zzABABABx", 2, 3) {
		t.Fatal("hasBlockRepeat() = false, want true")
	}
	if got := prefixRepeatLen("1111abc"); got != 4 {
		t.Fatalf("prefixRepeatLen() = %d, want 4", got)
	}
	if got := suffixRepeatLen("abcZZZZ"); got != 4 {
		t.Fatalf("suffixRepeatLen() = %d, want 4", got)
	}
	if got := uniqueCharCount("aaabbb"); got != 2 {
		t.Fatalf("uniqueCharCount() = %d, want 2", got)
	}
}
