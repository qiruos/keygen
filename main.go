package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
const leaderboardLimit = 1000

var base58Base = big.NewInt(58)
var gradeOrder = []string{"SSS", "SS", "S", "A", "B", "C", "D", "E"}

type config struct {
	prefix       string
	suffix       string
	contains     string
	repeat       int
	count        int
	maxProcs     int
	workers      int
	ignoreCase   bool
	showSpeed    bool
	verbose      bool
	minSaveGrade string
	outDir       string

	matchMode  string
	ruleFile   string
	listRules  bool
	builtinDir string
	ruleSpecs  multiFlag
}

type multiFlag []string

func (m *multiFlag) String() string {
	return strings.Join(*m, ",")
}

func (m *multiFlag) Set(value string) error {
	*m = append(*m, value)
	return nil
}

type compiledRule struct {
	label string
	match func(string) bool
}

type ruleGroup struct {
	name      string
	matchMode string
	rules     []compiledRule
}

type groupHit struct {
	groupName string
	matched   []string
}

type scoreStats struct {
	MatchedGroups         int `json:"matched_groups"`
	MatchedRules          int `json:"matched_rules"`
	LongestRepeat         int `json:"longest_repeat"`
	PrefixRepeat          int `json:"prefix_repeat"`
	SuffixRepeat          int `json:"suffix_repeat"`
	PrefixSuffixRepeatSum int `json:"prefix_suffix_repeat_sum"`
	DoublePairs           int `json:"double_pairs"`
	UniqueChars           int `json:"unique_chars"`
	MirrorLen             int `json:"mirror_len"`
}

type scoreInfo struct {
	Value   int        `json:"value"`
	Grade   string     `json:"grade"`
	DirName string     `json:"dir_name"`
	Reasons []string   `json:"reasons"`
	Stats   scoreStats `json:"stats"`
}

type result struct {
	address     string
	private     ed25519.PrivateKey
	hits        []groupHit
	wordBuckets []string
	score       scoreInfo
}

type ruleDoc struct {
	name        string
	description string
	example     string
}

type leaderboard struct {
	entries []leaderboardEntry
	limit   int
}

type leaderboardFile struct {
	UpdatedAt string             `json:"updated_at"`
	Limit     int                `json:"limit"`
	Entries   []leaderboardEntry `json:"entries"`
}

type leaderboardEntry struct {
	Address  string `json:"address"`
	FilePath string `json:"file_path,omitempty"`
	Score    int    `json:"score"`
}

func main() {
	cfg := parseFlags()
	cfg.minSaveGrade = strings.ToUpper(cfg.minSaveGrade)
	if cfg.listRules {
		printRuleCatalog()
		return
	}

	runtime.GOMAXPROCS(cfg.maxProcs)

	groups, err := buildRuleGroups(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "参数错误: %v\n", err)
		os.Exit(2)
	}

	if err := validateConfig(cfg, groups); err != nil {
		fmt.Fprintf(os.Stderr, "参数错误: %v\n", err)
		os.Exit(2)
	}

	if err := prepareOutputDirs(cfg.outDir); err != nil {
		fmt.Fprintf(os.Stderr, "创建输出目录失败: %v\n", err)
		os.Exit(1)
	}
	leaderboardPath := filepath.Join(cfg.outDir, "leaderboard.json")
	board, err := loadLeaderboard(leaderboardPath, leaderboardLimit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载榜单失败: %v\n", err)
		os.Exit(1)
	}

	targetText := "持续运行"
	if cfg.count > 0 {
		targetText = strconv.Itoa(cfg.count)
	}
	fmt.Printf("开始生成 Solana 靓号地址: workers=%d, max-procs=%d, 目标数量=%s\n", cfg.workers, cfg.maxProcs, targetText)
	fmt.Printf("评分目录根路径: %s\n", cfg.outDir)
	fmt.Printf("最小落盘等级: %s\n", cfg.minSaveGrade)
	fmt.Printf("榜单文件: %s (已加载 %d 条)\n", leaderboardPath, len(board.entries))
	describeGroups(groups)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var attempts atomic.Uint64
	var found atomic.Uint64

	if cfg.showSpeed {
		go printProgress(ctx, &attempts, &found)
	}

	results := make(chan result, cfg.workers)
	var wg sync.WaitGroup

	for i := 0; i < cfg.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			worker(ctx, cfg, groups, &attempts, &found, results, stop)
		}()
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	totalMatches := 0
	totalSaved := 0
	leaderboardDirty := false
	groupCounts := make(map[string]int)
	gradeCounts := make(map[string]int)
	savedGradeCounts := make(map[string]int)
	leaderboardTicker := time.NewTicker(3 * time.Second)
	defer leaderboardTicker.Stop()

	for running := true; running; {
		select {
		case <-leaderboardTicker.C:
			if leaderboardDirty {
				if err := saveLeaderboard(leaderboardPath, board); err != nil {
					fmt.Fprintf(os.Stderr, "定时写入榜单失败: %v\n", err)
				} else {
					leaderboardDirty = false
				}
			}
		case item, ok := <-results:
			if !ok {
				running = false
				continue
			}

			totalMatches++
			gradeCounts[item.score.Grade]++
			for _, hit := range item.hits {
				groupCounts[hit.groupName]++
			}

			if cfg.verbose {
				printResult(totalMatches, item)
			}

			if !shouldSaveGrade(item.score.Grade, cfg.minSaveGrade) {
				board.addResult(item, "")
				leaderboardDirty = true
				if cfg.verbose {
					fmt.Printf("跳过保存: grade=%s 低于最小落盘等级 %s\n", item.score.Grade, cfg.minSaveGrade)
				}
				continue
			}

			paths, err := saveArtifacts(cfg.outDir, item)
			if err != nil {
				fmt.Fprintf(os.Stderr, "保存产物失败 [%s]: %v\n", item.score.Grade, err)
				board.addResult(item, "")
				leaderboardDirty = true
				continue
			}
			board.addResult(item, paths.keypairPath)
			leaderboardDirty = true
			totalSaved++
			savedGradeCounts[item.score.Grade]++

			if cfg.verbose {
				fmt.Printf("已写入 [grade=%s]: %s\n", item.score.Grade, paths.keypairPath)
				fmt.Printf("已写入 [meta]: %s\n", paths.metaPath)
			} else if isHighlightGrade(item.score.Grade) {
				fmt.Printf("发现 %s 级 #%d: %s -> %s\n", item.score.Grade, totalMatches, item.address, paths.keypairPath)
			}
		}
	}

	fmt.Printf("停止，总尝试次数: %d，总命中数量: %d\n", attempts.Load(), totalMatches)
	if len(gradeCounts) > 0 {
		fmt.Println("评分统计:")
		for _, grade := range gradeOrder {
			if gradeCounts[grade] == 0 {
				continue
			}
			fmt.Printf("  - %s: %d\n", grade, gradeCounts[grade])
		}
	}
	fmt.Printf("实际落盘数量 (>= %s): %d\n", cfg.minSaveGrade, totalSaved)
	if len(savedGradeCounts) > 0 {
		fmt.Println("落盘统计:")
		for _, grade := range gradeOrder {
			if savedGradeCounts[grade] == 0 {
				continue
			}
			fmt.Printf("  - %s: %d\n", grade, savedGradeCounts[grade])
		}
	}
	if len(groupCounts) > 0 {
		fmt.Println("分组统计:")
		names := make([]string, 0, len(groupCounts))
		for name := range groupCounts {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Printf("  - %s: %d\n", name, groupCounts[name])
		}
	}
	if err := saveLeaderboard(leaderboardPath, board); err != nil {
		fmt.Fprintf(os.Stderr, "写入榜单失败: %v\n", err)
	} else {
		fmt.Printf("榜单已写入: %s (Top %d)\n", leaderboardPath, len(board.entries))
	}
}

func parseFlags() config {
	cfg := config{}
	flag.StringVar(&cfg.prefix, "prefix", "", "兼容旧接口: 地址前缀，例如 Taco")
	flag.StringVar(&cfg.suffix, "suffix", "", "兼容旧接口: 地址后缀，例如 888")
	flag.StringVar(&cfg.contains, "contains", "", "兼容旧接口: 地址中间包含的子串")
	flag.IntVar(&cfg.repeat, "repeat", 0, "兼容旧接口: 最少连续重复字符数")
	flag.IntVar(&cfg.count, "count", 0, "需要找到多少个地址，0 表示持续运行")
	flag.IntVar(&cfg.maxProcs, "max-procs", 1, "Go 运行时最多使用多少个 CPU 线程")
	flag.IntVar(&cfg.workers, "workers", 1, "并发 worker 数")
	flag.BoolVar(&cfg.ignoreCase, "ignore-case", false, "匹配时忽略大小写")
	flag.BoolVar(&cfg.showSpeed, "progress", true, "显示搜索速度和进度")
	flag.BoolVar(&cfg.verbose, "verbose", false, "打印每个命中地址的详细日志")
	flag.StringVar(&cfg.minSaveGrade, "min-save-grade", "B", "最低落盘等级，默认保存 B 及以上")
	flag.StringVar(&cfg.outDir, "out-dir", "output", "评分等级输出根目录，结果会写入 sss/ss/s/a/b/c/d/e 子目录")
	flag.StringVar(&cfg.matchMode, "match", "all", "自定义规则组匹配模式: all 或 any")
	flag.StringVar(&cfg.ruleFile, "rule-file", "", "从文件读取规则，每行一条，支持 # 注释")
	flag.StringVar(&cfg.builtinDir, "builtin-dir", "rules", "内置规则目录，默认自动加载全部 .rules 文件")
	flag.BoolVar(&cfg.listRules, "list-rules", false, "列出所有内置规则并退出")
	flag.Var(&cfg.ruleSpecs, "rule", "添加规则，例如 -rule prefix=Taco -rule prefix_repeat=4")
	flag.Parse()
	return cfg
}

func validateConfig(cfg config, groups []ruleGroup) error {
	if cfg.count < 0 {
		return fmt.Errorf("count 不能小于 0")
	}
	if cfg.maxProcs <= 0 {
		return fmt.Errorf("max-procs 必须大于 0")
	}
	if cfg.workers <= 0 {
		return fmt.Errorf("workers 必须大于 0")
	}
	if !isValidGrade(cfg.minSaveGrade) {
		return fmt.Errorf("min-save-grade 无效: %q", cfg.minSaveGrade)
	}
	if !slices.Contains([]string{"all", "any"}, cfg.matchMode) {
		return fmt.Errorf("match 只能是 all 或 any")
	}
	if len(groups) == 0 {
		return fmt.Errorf("没有可用规则组")
	}
	for _, group := range groups {
		if len(group.rules) == 0 {
			return fmt.Errorf("规则组 %q 没有可用规则", group.name)
		}
	}
	return nil
}

func buildRuleGroups(cfg config) ([]ruleGroup, error) {
	if hasCustomRules(cfg) {
		rules, err := buildRulesFromConfig(cfg)
		if err != nil {
			return nil, err
		}
		return []ruleGroup{{
			name:      "custom",
			matchMode: cfg.matchMode,
			rules:     rules,
		}}, nil
	}
	return loadBuiltInRuleGroups(cfg)
}

func hasCustomRules(cfg config) bool {
	return len(cfg.ruleSpecs) > 0 || cfg.ruleFile != "" || cfg.prefix != "" || cfg.suffix != "" || cfg.contains != "" || cfg.repeat > 0
}

func buildRulesFromConfig(cfg config) ([]compiledRule, error) {
	specs := make([]string, 0, len(cfg.ruleSpecs)+4)
	specs = append(specs, cfg.ruleSpecs...)

	if cfg.prefix != "" {
		specs = append(specs, "prefix="+cfg.prefix)
	}
	if cfg.suffix != "" {
		specs = append(specs, "suffix="+cfg.suffix)
	}
	if cfg.contains != "" {
		specs = append(specs, "contains="+cfg.contains)
	}
	if cfg.repeat > 0 {
		specs = append(specs, "repeat="+strconv.Itoa(cfg.repeat))
	}

	fileSpecs, err := readRuleFile(cfg.ruleFile)
	if err != nil {
		return nil, err
	}
	specs = append(specs, fileSpecs...)
	return compileRuleSpecs(specs, cfg.ignoreCase)
}

func loadBuiltInRuleGroups(cfg config) ([]ruleGroup, error) {
	entries, err := os.ReadDir(cfg.builtinDir)
	if err != nil {
		return nil, fmt.Errorf("读取内置规则目录失败: %w", err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".rules") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	if len(names) == 0 {
		return nil, fmt.Errorf("内置规则目录 %q 为空", cfg.builtinDir)
	}

	groups := make([]ruleGroup, 0, len(names))
	for _, name := range names {
		path := filepath.Join(cfg.builtinDir, name)
		specs, err := readRuleFile(path)
		if err != nil {
			return nil, err
		}
		rules, err := compileRuleSpecs(specs, cfg.ignoreCase)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if len(rules) == 0 {
			return nil, fmt.Errorf("%s: 没有可用规则", name)
		}
		groupName := strings.TrimSuffix(name, filepath.Ext(name))
		groups = append(groups, ruleGroup{
			name:      groupName,
			matchMode: "any",
			rules:     rules,
		})
	}
	return groups, nil
}

func compileRuleSpecs(specs []string, ignoreCase bool) ([]compiledRule, error) {
	rules := make([]compiledRule, 0, len(specs))
	for _, spec := range specs {
		rule, err := compileRuleSpec(spec, ignoreCase)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

func prepareOutputDirs(root string) error {
	for _, dirName := range []string{"sss", "ss", "s", "a", "b", "c", "d", "e"} {
		if err := os.MkdirAll(filepath.Join(root, dirName), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func readRuleFile(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打开规则文件失败: %w", err)
	}
	defer file.Close()

	var specs []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		specs = append(specs, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("读取规则文件失败: %w", err)
	}
	return specs, nil
}

func compileRuleSpec(spec string, ignoreCase bool) (compiledRule, error) {
	name, value, ok := strings.Cut(spec, "=")
	if !ok {
		return compiledRule{}, fmt.Errorf("规则格式错误: %q，要求 name=value", spec)
	}

	name = strings.TrimSpace(name)
	value = strings.TrimSpace(value)
	if name == "" || value == "" {
		return compiledRule{}, fmt.Errorf("规则格式错误: %q", spec)
	}

	switch name {
	case "prefix":
		return compileTextRule(spec, "prefix", value, ignoreCase)
	case "suffix":
		return compileTextRule(spec, "suffix", value, ignoreCase)
	case "contains":
		return compileTextRule(spec, "contains", value, ignoreCase)
	case "contains_all":
		return compileContainsAllRule(spec, value, ignoreCase)
	case "prefix_any":
		return compileAnyTextRule(spec, "prefix", value, ignoreCase)
	case "suffix_any":
		return compileAnyTextRule(spec, "suffix", value, ignoreCase)
	case "contains_any":
		return compileAnyTextRule(spec, "contains", value, ignoreCase)
	case "repeat":
		return compileThresholdRule(spec, value, maxRepeat)
	case "repeat_groups":
		return compileThresholdRule(spec, value, countRepeatGroups)
	case "prefix_repeat":
		return compileBoolIntRule(spec, value, hasPrefixRepeat)
	case "suffix_repeat":
		return compileBoolIntRule(spec, value, hasSuffixRepeat)
	case "unique_max":
		return compileBoolIntRule(spec, value, hasUniqueMax)
	case "unique_exact":
		return compileExactIntRule(spec, value, uniqueCharCount)
	case "mirror":
		return compileBoolIntRule(spec, value, hasMirror)
	case "double_pair":
		return compileThresholdRule(spec, value, countDoublePairs)
	case "block_repeat":
		return compileBlockRepeatRule(spec, value)
	case "regex":
		pattern := value
		if ignoreCase && !strings.HasPrefix(pattern, "(?i)") {
			pattern = "(?i)" + pattern
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return compiledRule{}, fmt.Errorf("regex 编译失败 %q: %w", spec, err)
		}
		return compiledRule{label: spec, match: re.MatchString}, nil
	default:
		return compiledRule{}, fmt.Errorf("不支持的规则: %q，可先运行 -list-rules 查看", name)
	}
}

func compileTextRule(spec string, mode string, value string, ignoreCase bool) (compiledRule, error) {
	if !isBase58Text(value) {
		return compiledRule{}, fmt.Errorf("规则 %q 包含非 Solana base58 字符", spec)
	}

	pattern := normalizeCase(value, ignoreCase)
	return compiledRule{
		label: spec,
		match: func(address string) bool {
			target := normalizeCase(address, ignoreCase)
			switch mode {
			case "prefix":
				return strings.HasPrefix(target, pattern)
			case "suffix":
				return strings.HasSuffix(target, pattern)
			case "contains":
				return strings.Contains(target, pattern)
			default:
				return false
			}
		},
	}, nil
}

func compileAnyTextRule(spec string, mode string, value string, ignoreCase bool) (compiledRule, error) {
	items, err := parseCSVPatterns(value)
	if err != nil {
		return compiledRule{}, fmt.Errorf("规则 %q 无效: %w", spec, err)
	}

	patterns := make([]string, 0, len(items))
	for _, item := range items {
		patterns = append(patterns, normalizeCase(item, ignoreCase))
	}

	return compiledRule{
		label: spec,
		match: func(address string) bool {
			target := normalizeCase(address, ignoreCase)
			for _, pattern := range patterns {
				switch mode {
				case "prefix":
					if strings.HasPrefix(target, pattern) {
						return true
					}
				case "suffix":
					if strings.HasSuffix(target, pattern) {
						return true
					}
				case "contains":
					if strings.Contains(target, pattern) {
						return true
					}
				}
			}
			return false
		},
	}, nil
}

func compileContainsAllRule(spec string, value string, ignoreCase bool) (compiledRule, error) {
	items, err := parseCSVPatterns(value)
	if err != nil {
		return compiledRule{}, fmt.Errorf("规则 %q 无效: %w", spec, err)
	}

	patterns := make([]string, 0, len(items))
	for _, item := range items {
		patterns = append(patterns, normalizeCase(item, ignoreCase))
	}

	return compiledRule{
		label: spec,
		match: func(address string) bool {
			target := normalizeCase(address, ignoreCase)
			for _, pattern := range patterns {
				if !strings.Contains(target, pattern) {
					return false
				}
			}
			return true
		},
	}, nil
}

func compileThresholdRule(spec string, value string, measure func(string) int) (compiledRule, error) {
	number, err := strconv.Atoi(value)
	if err != nil || number <= 0 {
		return compiledRule{}, fmt.Errorf("规则 %q 需要正整数", spec)
	}

	return compiledRule{
		label: spec,
		match: func(address string) bool {
			return measure(address) >= number
		},
	}, nil
}

func compileExactIntRule(spec string, value string, measure func(string) int) (compiledRule, error) {
	number, err := strconv.Atoi(value)
	if err != nil || number <= 0 {
		return compiledRule{}, fmt.Errorf("规则 %q 需要正整数", spec)
	}

	return compiledRule{
		label: spec,
		match: func(address string) bool {
			return measure(address) == number
		},
	}, nil
}

func compileBoolIntRule(spec string, value string, fn func(string, int) bool) (compiledRule, error) {
	number, err := strconv.Atoi(value)
	if err != nil || number <= 0 {
		return compiledRule{}, fmt.Errorf("规则 %q 需要正整数", spec)
	}

	return compiledRule{
		label: spec,
		match: func(address string) bool {
			return fn(address, number)
		},
	}, nil
}

func compileBlockRepeatRule(spec string, value string) (compiledRule, error) {
	sizeText, countText, ok := strings.Cut(value, ":")
	if !ok {
		return compiledRule{}, fmt.Errorf("规则 %q 需要 size:count 格式，例如 2:3", spec)
	}

	size, err := strconv.Atoi(strings.TrimSpace(sizeText))
	if err != nil || size <= 0 {
		return compiledRule{}, fmt.Errorf("规则 %q 的 size 必须是正整数", spec)
	}
	count, err := strconv.Atoi(strings.TrimSpace(countText))
	if err != nil || count <= 1 {
		return compiledRule{}, fmt.Errorf("规则 %q 的 count 必须大于 1", spec)
	}

	return compiledRule{
		label: spec,
		match: func(address string) bool {
			return hasBlockRepeat(address, size, count)
		},
	}, nil
}

func parseCSVPatterns(value string) ([]string, error) {
	parts := strings.Split(value, ",")
	items := make([]string, 0, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		if !isBase58Text(item) {
			return nil, fmt.Errorf("包含非 Solana base58 字符: %q", item)
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("至少要有一个有效字符串")
	}
	return items, nil
}

func normalizeCase(s string, ignoreCase bool) string {
	if ignoreCase {
		return strings.ToLower(s)
	}
	return s
}

func isBase58Text(s string) bool {
	for _, r := range s {
		if !strings.ContainsRune(base58Alphabet, r) {
			return false
		}
	}
	return true
}

func describeGroups(groups []ruleGroup) {
	fmt.Println("规则组:")
	for _, group := range groups {
		fmt.Printf("  - %s (%s, %d 条规则)\n", group.name, group.matchMode, len(group.rules))
	}
}

func worker(
	ctx context.Context,
	cfg config,
	groups []ruleGroup,
	attempts *atomic.Uint64,
	found *atomic.Uint64,
	results chan<- result,
	stop context.CancelFunc,
) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			fmt.Fprintf(os.Stderr, "生成密钥失败: %v\n", err)
			continue
		}

		address := base58Encode(pub)
		attempts.Add(1)

		hits := matchGroups(address, groups)
		if len(hits) == 0 {
			continue
		}

		score := calculateScore(address, hits)

		current := found.Add(1)
		if cfg.count > 0 && int(current) > cfg.count {
			stop()
			return
		}

		results <- result{
			address:     address,
			private:     priv,
			hits:        hits,
			wordBuckets: extractWordBuckets(address, hits, cfg.ignoreCase),
			score:       score,
		}

		if cfg.count > 0 && int(current) >= cfg.count {
			stop()
			return
		}
	}
}

func matchGroups(address string, groups []ruleGroup) []groupHit {
	hits := make([]groupHit, 0, len(groups))
	for _, group := range groups {
		matched := matchRules(address, group.rules, group.matchMode)
		if len(matched) == 0 {
			continue
		}
		hits = append(hits, groupHit{
			groupName: group.name,
			matched:   matched,
		})
	}
	return hits
}

func matchRules(address string, rules []compiledRule, mode string) []string {
	matched := make([]string, 0, len(rules))
	for _, rule := range rules {
		if rule.match(address) {
			matched = append(matched, rule.label)
			continue
		}
		if mode == "all" {
			return nil
		}
	}

	if mode == "any" && len(matched) == 0 {
		return nil
	}
	return matched
}

func maxRepeat(s string) int {
	if len(s) == 0 {
		return 0
	}

	maxRun := 1
	run := 1
	for i := 1; i < len(s); i++ {
		if s[i] == s[i-1] {
			run++
			if run > maxRun {
				maxRun = run
			}
			continue
		}
		run = 1
	}
	return maxRun
}

func hasPrefixRepeat(s string, n int) bool {
	if len(s) < n {
		return false
	}
	for i := 1; i < n; i++ {
		if s[i] != s[0] {
			return false
		}
	}
	return true
}

func hasSuffixRepeat(s string, n int) bool {
	if len(s) < n {
		return false
	}
	start := len(s) - n
	for i := start + 1; i < len(s); i++ {
		if s[i] != s[start] {
			return false
		}
	}
	return true
}

func hasUniqueMax(s string, n int) bool {
	seen := make(map[byte]struct{}, n+1)
	for i := 0; i < len(s); i++ {
		seen[s[i]] = struct{}{}
		if len(seen) > n {
			return false
		}
	}
	return true
}

func hasMirror(s string, n int) bool {
	if len(s) < 2*n {
		return false
	}
	return s[:n] == s[len(s)-n:]
}

func countDoublePairs(s string) int {
	pairs := 0
	for i := 0; i < len(s)-1; {
		if s[i] == s[i+1] {
			pairs++
			i += 2
			continue
		}
		i++
	}
	return pairs
}

func countRepeatGroups(s string) int {
	if len(s) == 0 {
		return 0
	}

	groups := 0
	run := 1
	for i := 1; i < len(s); i++ {
		if s[i] == s[i-1] {
			run++
			continue
		}
		if run >= 3 {
			groups++
		}
		run = 1
	}
	if run >= 3 {
		groups++
	}
	return groups
}

func hasBlockRepeat(s string, size int, count int) bool {
	if size <= 0 || count <= 1 || len(s) < size*count {
		return false
	}

	limit := len(s) - size*count
	for start := 0; start <= limit; start++ {
		block := s[start : start+size]
		matched := true
		for step := 1; step < count; step++ {
			next := start + step*size
			if s[next:next+size] != block {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func prefixRepeatLen(s string) int {
	if len(s) == 0 {
		return 0
	}
	run := 1
	for i := 1; i < len(s); i++ {
		if s[i] != s[0] {
			break
		}
		run++
	}
	return run
}

func suffixRepeatLen(s string) int {
	if len(s) == 0 {
		return 0
	}
	run := 1
	last := s[len(s)-1]
	for i := len(s) - 2; i >= 0; i-- {
		if s[i] != last {
			break
		}
		run++
	}
	return run
}

func uniqueCharCount(s string) int {
	seen := make(map[byte]struct{}, len(s))
	for i := 0; i < len(s); i++ {
		seen[s[i]] = struct{}{}
	}
	return len(seen)
}

func mirrorLen(s string) int {
	limit := len(s) / 2
	size := 0
	for i := 0; i < limit; i++ {
		if s[i] != s[len(s)-1-i] {
			break
		}
		size++
	}
	return size
}

func exponentialBonus(level int, threshold int, base int) int {
	if level < threshold || base <= 0 {
		return 0
	}

	maxInt := int(^uint(0) >> 1)
	bonus := base
	for step := threshold; step < level; step++ {
		if bonus > maxInt/2 {
			return maxInt
		}
		bonus *= 2
	}
	return bonus
}

func edgeRepeatBonus(prefixRepeat int, suffixRepeat int) int {
	if prefixRepeat < 2 || suffixRepeat < 2 {
		return 0
	}

	sum := prefixRepeat + suffixRepeat
	if sum < 5 {
		return 0
	}
	return (sum - 4) * 6
}

func calculateScore(address string, hits []groupHit) scoreInfo {
	stats := scoreStats{
		MatchedGroups: len(hits),
		MatchedRules:  countMatchedRules(hits),
		LongestRepeat: maxRepeat(address),
		PrefixRepeat:  prefixRepeatLen(address),
		SuffixRepeat:  suffixRepeatLen(address),
		DoublePairs:   countDoublePairs(address),
		UniqueChars:   uniqueCharCount(address),
		MirrorLen:     mirrorLen(address),
	}
	stats.PrefixSuffixRepeatSum = stats.PrefixRepeat + stats.SuffixRepeat

	score := 0
	reasons := make([]string, 0, 8)

	groupBonus := stats.MatchedGroups * 8
	score += groupBonus
	reasons = append(reasons, fmt.Sprintf("命中 %d 个规则组 (+%d)", stats.MatchedGroups, groupBonus))

	ruleBonus := stats.MatchedRules * 6
	score += ruleBonus
	reasons = append(reasons, fmt.Sprintf("命中 %d 条规则 (+%d)", stats.MatchedRules, ruleBonus))

	if stats.LongestRepeat >= 3 {
		bonus := exponentialBonus(stats.LongestRepeat, 3, 12)
		score += bonus
		reasons = append(reasons, fmt.Sprintf("最长连续重复 %d (+%d)", stats.LongestRepeat, bonus))
	}
	if stats.PrefixRepeat >= 2 {
		bonus := exponentialBonus(stats.PrefixRepeat, 2, 12)
		score += bonus
		reasons = append(reasons, fmt.Sprintf("前缀重复 %d (+%d)", stats.PrefixRepeat, bonus))
	}
	if stats.SuffixRepeat >= 2 {
		bonus := exponentialBonus(stats.SuffixRepeat, 2, 12)
		score += bonus
		reasons = append(reasons, fmt.Sprintf("后缀重复 %d (+%d)", stats.SuffixRepeat, bonus))
	}
	if bonus := edgeRepeatBonus(stats.PrefixRepeat, stats.SuffixRepeat); bonus > 0 {
		score += bonus
		reasons = append(reasons, fmt.Sprintf("前后缀重复合计 %d (+%d)", stats.PrefixSuffixRepeatSum, bonus))
	}
	if stats.DoublePairs >= 2 {
		bonus := stats.DoublePairs * 3
		score += bonus
		reasons = append(reasons, fmt.Sprintf("双连字符 %d 组 (+%d)", stats.DoublePairs, bonus))
	}
	if stats.MirrorLen >= 2 {
		bonus := stats.MirrorLen * 7
		score += bonus
		reasons = append(reasons, fmt.Sprintf("镜像长度 %d (+%d)", stats.MirrorLen, bonus))
	}
	if stats.UniqueChars <= 10 {
		bonus := (11 - stats.UniqueChars) * 3
		score += bonus
		reasons = append(reasons, fmt.Sprintf("字符集较小 %d 种 (+%d)", stats.UniqueChars, bonus))
	}

	patternBonus, patternReasons := matchedPatternBonus(hits)
	score += patternBonus
	reasons = append(reasons, patternReasons...)

	grade, dirName := classifyScore(score)
	return scoreInfo{
		Value:   score,
		Grade:   grade,
		DirName: dirName,
		Reasons: reasons,
		Stats:   stats,
	}
}

func countMatchedRules(hits []groupHit) int {
	total := 0
	for _, hit := range hits {
		total += len(hit.matched)
	}
	return total
}

func matchedPatternBonus(hits []groupHit) (int, []string) {
	total := 0
	reasons := make([]string, 0, 4)
	seen := make(map[string]struct{})
	for _, hit := range hits {
		for _, label := range hit.matched {
			if _, ok := seen[label]; ok {
				continue
			}
			seen[label] = struct{}{}
			switch {
			case strings.HasPrefix(label, "prefix="):
				total += 18
				reasons = append(reasons, fmt.Sprintf("固定前缀命中 (+18): %s", label))
			case strings.HasPrefix(label, "suffix="):
				total += 16
				reasons = append(reasons, fmt.Sprintf("固定后缀命中 (+16): %s", label))
			case strings.HasPrefix(label, "contains="):
				total += 14
				reasons = append(reasons, fmt.Sprintf("固定子串命中 (+14): %s", label))
			case strings.HasPrefix(label, "contains_all="):
				total += 30
				reasons = append(reasons, fmt.Sprintf("多词同时命中 (+30): %s", label))
			case strings.HasPrefix(label, "prefix_any="):
				total += 30
				reasons = append(reasons, fmt.Sprintf("候选前缀命中 (+30): %s", label))
			case strings.HasPrefix(label, "suffix_any="):
				total += 30
				reasons = append(reasons, fmt.Sprintf("候选后缀命中 (+30): %s", label))
			case strings.HasPrefix(label, "contains_any="):
				total += 14
				reasons = append(reasons, fmt.Sprintf("候选词命中 (+14): %s", label))
			case strings.HasPrefix(label, "repeat_groups="):
				total += 18
				reasons = append(reasons, fmt.Sprintf("多重复段命中 (+18): %s", label))
			case strings.HasPrefix(label, "unique_exact="):
				total += 14
				reasons = append(reasons, fmt.Sprintf("精确字符集命中 (+14): %s", label))
			case strings.HasPrefix(label, "block_repeat="):
				total += 22
				reasons = append(reasons, fmt.Sprintf("块重复命中 (+22): %s", label))
			case strings.HasPrefix(label, "regex="):
				total += 16
				reasons = append(reasons, fmt.Sprintf("正则命中 (+16): %s", label))
			}
		}
	}
	return total, reasons
}

func extractWordBuckets(address string, hits []groupHit, ignoreCase bool) []string {
	target := normalizeCase(address, ignoreCase)
	seen := make(map[string]struct{})

	for _, hit := range hits {
		if hit.groupName != "words" {
			continue
		}
		for _, label := range hit.matched {
			name, raw, ok := strings.Cut(label, "=")
			if !ok {
				continue
			}
			for _, bucket := range matchedBucketsForRule(target, name, raw, ignoreCase) {
				seen[bucket] = struct{}{}
			}
		}
	}

	if len(seen) == 0 {
		return nil
	}

	buckets := make([]string, 0, len(seen))
	for bucket := range seen {
		buckets = append(buckets, bucket)
	}
	sort.Strings(buckets)
	return buckets
}

func matchedBucketsForRule(target string, ruleName string, raw string, ignoreCase bool) []string {
	matchText := func(mode string, pattern string) bool {
		normalized := normalizeCase(strings.TrimSpace(pattern), ignoreCase)
		switch mode {
		case "prefix":
			return strings.HasPrefix(target, normalized)
		case "suffix":
			return strings.HasSuffix(target, normalized)
		case "contains":
			return strings.Contains(target, normalized)
		default:
			return false
		}
	}

	switch ruleName {
	case "prefix", "suffix", "contains":
		if matchText(ruleName, raw) {
			return []string{strings.TrimSpace(raw)}
		}
	case "prefix_any", "suffix_any", "contains_any":
		mode := strings.TrimSuffix(ruleName, "_any")
		parts := strings.Split(raw, ",")
		buckets := make([]string, 0, len(parts))
		for _, part := range parts {
			pattern := strings.TrimSpace(part)
			if pattern == "" {
				continue
			}
			if matchText(mode, pattern) {
				buckets = append(buckets, pattern)
			}
		}
		return buckets
	}

	return nil
}

func classifyScore(score int) (string, string) {
	switch {
	case score >= 300:
		return "SSS", "sss"
	case score >= 240:
		return "SS", "ss"
	case score >= 180:
		return "S", "s"
	case score >= 140:
		return "A", "a"
	case score >= 110:
		return "B", "b"
	case score >= 80:
		return "C", "c"
	case score >= 60:
		return "D", "d"
	default:
		return "E", "e"
	}
}

func base58Encode(input []byte) string {
	if len(input) == 0 {
		return ""
	}

	x := new(big.Int).SetBytes(input)
	zero := big.NewInt(0)
	mod := new(big.Int)

	encoded := make([]byte, 0, len(input)*2)
	for x.Cmp(zero) > 0 {
		x.DivMod(x, base58Base, mod)
		encoded = append(encoded, base58Alphabet[mod.Int64()])
	}

	for _, b := range input {
		if b != 0 {
			break
		}
		encoded = append(encoded, base58Alphabet[0])
	}

	reverseBytes(encoded)
	return string(encoded)
}

func reverseBytes(data []byte) {
	for left, right := 0, len(data)-1; left < right; left, right = left+1, right-1 {
		data[left], data[right] = data[right], data[left]
	}
}

func printProgress(ctx context.Context, attempts *atomic.Uint64, found *atomic.Uint64) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	var last uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			current := attempts.Load()
			speed := float64(current-last) / 2
			last = current
			fmt.Printf("[进度] 尝试=%d, 命中地址=%d, 速度=%.0f addr/s\n", current, found.Load(), speed)
		}
	}
}

func printResult(index int, item result) {
	keypairJSON, _ := marshalKeypair(item.private)
	fmt.Printf("\n命中 #%d\n", index)
	fmt.Printf("Address: %s\n", item.address)
	fmt.Printf("Score: %d (%s)\n", item.score.Value, item.score.Grade)
	for _, hit := range item.hits {
		fmt.Printf("Group: %s | Rules: %s\n", hit.groupName, strings.Join(hit.matched, ", "))
	}
	for _, reason := range item.score.Reasons {
		fmt.Printf("Reason: %s\n", reason)
	}
	fmt.Printf("PrivateKey(base58): %s\n", base58Encode(item.private))
	fmt.Printf("Keypair(JSON): %s\n", keypairJSON)
}

type savedPaths struct {
	keypairPath string
	metaPath    string
}

type keypairMetadata struct {
	Address          string    `json:"address"`
	Score            scoreInfo `json:"score"`
	Groups           []metaHit `json:"groups"`
	PrivateKeyBase58 string    `json:"private_key_base58"`
}

type metaHit struct {
	GroupName string   `json:"group_name"`
	Matched   []string `json:"matched"`
}

func loadLeaderboard(path string, limit int) (*leaderboard, error) {
	board := &leaderboard{limit: limit}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return board, nil
		}
		return nil, err
	}

	var payload leaderboardFile
	if err := json.Unmarshal(data, &payload); err == nil {
		board.entries = append(board.entries, payload.Entries...)
		board.normalize()
		return board, nil
	}

	legacy, err := loadLegacyLeaderboard(data, filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("解析榜单文件失败: %w", err)
	}
	board.entries = append(board.entries, legacy...)
	board.normalize()
	return board, nil
}

func saveLeaderboard(path string, board *leaderboard) error {
	payload := leaderboardFile{
		UpdatedAt: time.Now().Format(time.RFC3339),
		Limit:     board.limit,
		Entries:   board.entries,
	}

	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func loadLegacyLeaderboard(data []byte, root string) ([]leaderboardEntry, error) {
	type legacyEntry struct {
		Address string    `json:"address"`
		Score   scoreInfo `json:"score"`
	}
	type legacyFile struct {
		Entries []legacyEntry `json:"entries"`
	}

	var payload legacyFile
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}

	entries := make([]leaderboardEntry, 0, len(payload.Entries))
	for _, item := range payload.Entries {
		entry := leaderboardEntry{
			Address: item.Address,
			Score:   item.Score.Value,
		}
		if item.Score.DirName != "" && item.Address != "" {
			candidate := filepath.Join(root, item.Score.DirName, item.Address+".json")
			if _, err := os.Stat(candidate); err == nil {
				entry.FilePath = candidate
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (b *leaderboard) addResult(item result, filePath string) {
	entry := leaderboardEntry{
		Address:  item.address,
		FilePath: filePath,
		Score:    item.score.Value,
	}

	for i := range b.entries {
		if b.entries[i].Address != entry.Address {
			continue
		}
		if b.entries[i].Score > entry.Score {
			return
		}
		if b.entries[i].Score == entry.Score && b.entries[i].FilePath != "" && entry.FilePath == "" {
			return
		}
		b.entries[i] = entry
		b.normalize()
		return
	}

	b.entries = append(b.entries, entry)
	b.normalize()
}

func (b *leaderboard) normalize() {
	sort.Slice(b.entries, func(i int, j int) bool {
		left := b.entries[i]
		right := b.entries[j]
		if left.Score != right.Score {
			return left.Score > right.Score
		}
		if left.FilePath != right.FilePath {
			return left.FilePath != ""
		}
		return left.Address < right.Address
	})

	deduped := make([]leaderboardEntry, 0, len(b.entries))
	seen := make(map[string]struct{}, len(b.entries))
	for _, entry := range b.entries {
		if _, ok := seen[entry.Address]; ok {
			continue
		}
		seen[entry.Address] = struct{}{}
		deduped = append(deduped, entry)
		if len(deduped) >= b.limit {
			break
		}
	}
	b.entries = deduped
}

func saveArtifacts(root string, item result) (savedPaths, error) {
	dir := filepath.Join(root, item.score.DirName)
	keypairPath := filepath.Join(dir, item.address+".json")
	metaPath := filepath.Join(dir, item.address+".meta.json")

	data, err := marshalKeypairIndent(item.private)
	if err != nil {
		return savedPaths{}, err
	}

	meta, err := marshalMetadata(item)
	if err != nil {
		return savedPaths{}, err
	}

	if err := writeArtifactPair(keypairPath, metaPath, data, meta); err != nil {
		return savedPaths{}, err
	}

	for _, bucket := range item.wordBuckets {
		wordDir := filepath.Join(root, "words", bucket)
		wordKeypairPath := filepath.Join(wordDir, item.address+".json")
		wordMetaPath := filepath.Join(wordDir, item.address+".meta.json")
		if err := writeArtifactPair(wordKeypairPath, wordMetaPath, data, meta); err != nil {
			return savedPaths{}, err
		}
	}

	return savedPaths{
		keypairPath: keypairPath,
		metaPath:    metaPath,
	}, nil
}

func writeArtifactPair(keypairPath string, metaPath string, data []byte, meta []byte) error {
	if err := os.MkdirAll(filepath.Dir(keypairPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(keypairPath, data, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(metaPath, meta, 0o600); err != nil {
		return err
	}
	return nil
}

func marshalKeypair(priv ed25519.PrivateKey) ([]byte, error) {
	return json.Marshal(keypairBytes(priv))
}

func marshalKeypairIndent(priv ed25519.PrivateKey) ([]byte, error) {
	return json.MarshalIndent(keypairBytes(priv), "", "  ")
}

func marshalMetadata(item result) ([]byte, error) {
	payload := keypairMetadata{
		Address:          item.address,
		Score:            item.score,
		Groups:           toMetaHits(item.hits),
		PrivateKeyBase58: base58Encode(item.private),
	}
	return json.MarshalIndent(payload, "", "  ")
}

func toMetaHits(hits []groupHit) []metaHit {
	groups := make([]metaHit, 0, len(hits))
	for _, hit := range hits {
		groups = append(groups, metaHit{
			GroupName: hit.groupName,
			Matched:   append([]string(nil), hit.matched...),
		})
	}
	return groups
}

func isHighlightGrade(grade string) bool {
	switch grade {
	case "A", "S", "SS", "SSS":
		return true
	default:
		return false
	}
}

func isValidGrade(grade string) bool {
	for _, item := range gradeOrder {
		if grade == item {
			return true
		}
	}
	return false
}

func gradeRank(grade string) int {
	for i, item := range gradeOrder {
		if grade == item {
			return i
		}
	}
	return len(gradeOrder)
}

func shouldSaveGrade(grade string, minGrade string) bool {
	return gradeRank(grade) <= gradeRank(minGrade)
}

func keypairBytes(priv ed25519.PrivateKey) []int {
	values := make([]int, len(priv))
	for i, b := range priv {
		values[i] = int(b)
	}
	return values
}

func printRuleCatalog() {
	fmt.Println("Solana vanity rule catalog")
	fmt.Println()
	fmt.Println("注意: Solana 地址使用 base58，不能包含字符 0 / O / I / l。")
	fmt.Println()
	for _, doc := range ruleCatalog() {
		fmt.Printf("- %s: %s\n", doc.name, doc.description)
		fmt.Printf("  示例: -rule %s\n", doc.example)
	}
	fmt.Println()
	fmt.Println("默认行为:")
	fmt.Println("  自动加载 rules/*.rules 下的全部规则组")
	fmt.Println("  每个地址会计算分数，并写入 output/<grade>/")
	fmt.Println("  默认 max-procs=1, workers=1，不会超过 1 个 CPU")
	fmt.Println("  count=0 时持续运行，直到收到 Ctrl+C")
	fmt.Println()
	fmt.Println("自定义行为:")
	fmt.Println("  使用 -rule 或 -rule-file 时，只启用 custom 规则组")
	fmt.Println("  但输出目录仍然按 score grade 划分")
}

func ruleCatalog() []ruleDoc {
	return []ruleDoc{
		{name: "prefix", description: "固定前缀", example: "prefix=Taco"},
		{name: "suffix", description: "固定后缀", example: "suffix=888"},
		{name: "contains", description: "包含固定子串", example: "contains=jup"},
		{name: "contains_all", description: "必须同时包含多个子串", example: "contains_all=vip,88"},
		{name: "prefix_any", description: "前缀命中多个候选之一", example: "prefix_any=Taco,jup,ray"},
		{name: "suffix_any", description: "后缀命中多个候选之一", example: "suffix_any=888,999,666"},
		{name: "contains_any", description: "包含多个候选词之一", example: "contains_any=taco,jup,ray,pump"},
		{name: "repeat", description: "任意位置出现至少 N 个连续重复字符", example: "repeat=4"},
		{name: "repeat_groups", description: "至少出现 N 段重复字符，每段至少 3 连，例如 AAA、111、zzz", example: "repeat_groups=3"},
		{name: "prefix_repeat", description: "开头 N 个字符完全相同", example: "prefix_repeat=4"},
		{name: "suffix_repeat", description: "结尾 N 个字符完全相同", example: "suffix_repeat=4"},
		{name: "unique_max", description: "整个地址最多只使用 N 种不同字符，辨识度很强", example: "unique_max=6"},
		{name: "unique_exact", description: "整个地址恰好使用 N 种不同字符", example: "unique_exact=5"},
		{name: "mirror", description: "前 N 个字符和后 N 个字符相同", example: "mirror=3"},
		{name: "double_pair", description: "至少出现 N 组双连字符，例如 AA、11、zz", example: "double_pair=3"},
		{name: "block_repeat", description: "任意块连续重复，格式 size:count，例如 2:3 表示 ABABAB", example: "block_repeat=2:3"},
		{name: "regex", description: "自定义正则，适合扩展复杂规则", example: "regex=^(11|22).*(888|999)$"},
	}
}
