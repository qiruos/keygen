# Solana 靓号生成器

这是一个常驻运行的 Go CLI。

默认行为不是一次性筛选，而是：

- 自动加载 `rules/*.rules` 下的全部内置规则组
- 每个命中地址都会计算分数和等级
- 输出按评分等级写入不同目录
- 运行中维护一个按分数排序的 Top 1000 榜单
- 默认会把 `B` 及以上结果写入输出文件，`C/D/E` 只统计，不默认写文件
- 默认只使用 `1` 个 CPU 线程和 `1` 个 worker
- 默认持续运行，直到你按 `Ctrl+C`

## 默认启动

直接运行：

```bash
go run .
```

默认会创建这样的目录结构：

```text
output/
  sss/
  ss/
  s/
  a/
  b/
  c/
  d/
  e/
  words/
  leaderboard.json
```

同一个地址会先按评分等级保存一份。
如果它命中了 `words` 规则组里的具体词，还会额外复制到 `output/words/<词>/`。
如果同一个地址同时命中多个词，就会各复制一份到多个词目录。
评分等级从高到低为：`SSS`、`SS`、`S`、`A`、`B`、`C`、`D`、`E`。
例如：

- `output/c/<address>.json`：Solana keypair 数组，兼容 CLI 常用格式
- `output/c/<address>.meta.json`：评分、命中规则组、命中原因
- `output/words/vip/<address>.json`：额外按命中词归档的一份 keypair
- `output/words/88/<address>.meta.json`：对应的元数据副本
- `output/leaderboard.json`：按分数排序的 Top 1000 榜单，只保存地址、分数、文件路径，启动时会加载；同分时按地址字符串顺序排序，运行中每 5 秒自动写入一次，退出时会覆盖写回

## 默认规则组

- `rules/repeats.rules`：重复字符、头尾呼应、双对子
- `rules/structures.rules`：结构重复、块循环、精确字符集
- `rules/words.rules`：特殊单词、品牌词、吉利尾号
- `rules/mixed.rules`：混合型规则池，适合持续捞不同风格

你只要往 `rules/` 目录继续加新的 `.rules` 文件，程序默认就会自动启用这个新规则组；评分和输出等级会自动生效。

## 规则列表

查看支持的规则类型：

```bash
go run . -list-rules
```

当前支持：

- `prefix=TEXT`：固定前缀
- `suffix=TEXT`：固定后缀
- `contains=TEXT`：包含固定子串
- `contains_all=A,B,C`：必须同时包含多个固定子串
- `prefix_any=A,B,C`：前缀命中多个候选之一
- `suffix_any=A,B,C`：后缀命中多个候选之一
- `contains_any=A,B,C`：包含多个候选词之一
- `repeat=N`：任意位置至少 `N` 个连续重复字符
- `repeat_groups=N`：至少出现 `N` 段重复字符，每段至少 3 连
- `prefix_repeat=N`：开头连续 `N` 个字符相同
- `suffix_repeat=N`：结尾连续 `N` 个字符相同
- `unique_max=N`：整个地址最多 `N` 种不同字符
- `unique_exact=N`：整个地址恰好 `N` 种不同字符
- `mirror=N`：前 `N` 个字符和后 `N` 个字符相同
- `double_pair=N`：至少 `N` 组双连字符
- `block_repeat=SIZE:COUNT`：任意块连续重复，例如 `2:3` 表示 `ABABAB`
- `regex=...`：自定义复杂规则

## 常见靓号思路

- 重复型：`repeat=5`、`prefix_repeat=5`、`suffix_repeat=5`
- 数字尾巴：`suffix_any=88,888,666,999`
- 品牌词：`contains_any=taco,jup,ray,pump`
- 头尾呼应：`mirror=4`
- 低字符集：`unique_max=6`
- 精确字符集：`unique_exact=5`
- 双对子：`double_pair=3`
- 多重复段：`repeat_groups=3`
- 块循环：`block_repeat=2:3`
- 混合池子：多个规则放进一个 `.rules` 文件

## 规则文件格式

规则文件一行一条，支持 `#` 注释：

```text
# 重复类
prefix_repeat=4
suffix_repeat=4
repeat=5
double_pair=4
```

例如你新增：

```text
rules/lucky.rules
```

内容：

```text
suffix_any=88,888,666,999
prefix_repeat=5
double_pair=4
```

下次启动时它会自动参与评分和分级输出，例如：

```text
output/b/
```

## 自定义模式

如果你显式传了 `-rule` 或 `-rule-file`，程序只会启用一个 `custom` 规则组，不再自动加载全部内置组。

例如：

```bash
go run . -rule prefix=Taco -rule suffix=888 -match all
go run . -rule-file rules/repeats.rules -match any
```

这类输出仍然会写到评分等级目录，例如：

```text
output/a/
```

## 常用参数

- `-count=0`：持续运行，默认值
- `-count=100`：命中 100 个地址后退出
- `-max-procs=1`：最多使用 1 个 CPU 线程，默认值
- `-workers=N`：并发 worker 数
- `-progress=false`：关闭进度输出
- `-verbose=true`：打印每个命中地址的详细日志
- `-min-save-grade=B`：最低落盘等级，默认值，表示保存 `B` 及以上
- `-out-dir=DIR`：修改输出根目录
- `-match=all|any`：自定义规则组的匹配方式
- `-builtin-dir=DIR`：修改默认规则目录

## Base58 限制

Solana 地址是 base58，不能包含这些字符：

- `0`
- `O`
- `I`
- `l`

所以一些自然词实际上不可能出现，比如 `sol`、`moon`、`bonk`、`gold`。

更适合的词有：

- `taco`
- `jup`
- `ray`
- `pump`
- `max`
- `safe`
- `gem`
- `cat`

## 兼容旧参数

下面这些旧参数依然可用，它们会自动转换成规则：

```bash
go run . -prefix Taco -suffix 888 -repeat 4
```
