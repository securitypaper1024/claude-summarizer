package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	SessionRoot string        `yaml:"session_root"`
	StateFile   string        `yaml:"state_file"`
	LogFile     string        `yaml:"log_file"`
	LogLevel    string        `yaml:"log_level"`
	Timezone    string        `yaml:"timezone"`
	Schedule    []string      `yaml:"schedule"`
	Claude      ClaudeConfig  `yaml:"claude"`
	LarkCLI     LarkCLIConfig `yaml:"lark_cli"`
	Summary     SummaryConfig `yaml:"summary"`
	Service     ServiceConfig `yaml:"service"`
	Run         RunConfig     `yaml:"run"`
	Env         map[string]string `yaml:"env"`
}

type ClaudeConfig struct {
	Bin        string `yaml:"bin"`
	TimeoutSec int    `yaml:"timeout_sec"`
	Model      string `yaml:"model"`
}

type LarkCLIConfig struct {
	Bin         string `yaml:"bin"`
	WikiSpaceID string `yaml:"wiki_space_id"` // optional: move created docs into this wiki space
}

type SummaryConfig struct {
	MinNewEvents         int    `yaml:"min_new_events"`
	MaxCharsPerSession   int    `yaml:"max_chars_per_session"`
	PromptFile           string `yaml:"prompt_file"`            // deprecated (v1 per-session); kept for back-compat
	DailyPromptFile      string `yaml:"daily_prompt_file"`      // v2: daily by-theme prompt file
	DefaultPrompt        string `yaml:"default_prompt"`         // deprecated (v1)
	DailyPrompt          string `yaml:"daily_prompt"`           // v2 inline override of the embedded daily prompt
	FeedbackLoopSignature string `yaml:"feedback_loop_signature"` // skip sessions whose first user message starts with this
}

type ServiceConfig struct {
	UserName    string `yaml:"user_name"`
	Password    string `yaml:"password"`
	DisplayName string `yaml:"display_name"`
	Description string `yaml:"description"`
}

type RunConfig struct {
	MaxWorkers       int `yaml:"max_workers"`
	PerTriggerMaxSec int `yaml:"per_trigger_max_sec"`
}

func Load(path string) (*Config, error) {
	cfg := defaults()

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
		applyDefaults(cfg)
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func defaults() *Config {
	home, _ := os.UserHomeDir()
	sessionRoot := filepath.Join(home, ".claude", "projects")
	stateDir := filepath.Join(home, ".claude-summarizer")

	return &Config{
		SessionRoot: sessionRoot,
		StateFile:   filepath.Join(stateDir, "state.json"),
		LogFile:     filepath.Join(stateDir, "logs", "run.log"),
		LogLevel:    "INFO",
		Timezone:    "Asia/Shanghai",
		Schedule:    []string{"0 12 * * *", "0 17 * * *", "0 0 * * *"},
		Claude: ClaudeConfig{
			Bin:        defaultClaudeBin(),
			TimeoutSec: 300,
			Model:      "",
		},
		LarkCLI: LarkCLIConfig{
			Bin: defaultLarkCLIBin(),
		},
		Summary: SummaryConfig{
			MinNewEvents:         5,
			MaxCharsPerSession:   60000,
			PromptFile:           "",
			DailyPromptFile:      "",
			DefaultPrompt:        defaultPrompt,
			DailyPrompt:          dailyPrompt,
			FeedbackLoopSignature: feedbackLoopSignature,
		},
		Service: ServiceConfig{
			UserName:    "",
			Password:    "",
			DisplayName: "Claude Summarizer",
			Description: "Daily summarization of Claude Code sessions, uploaded to Feishu.",
		},
		Run: RunConfig{
			MaxWorkers:       1,
			PerTriggerMaxSec: 1800,
		},
	}
}

func applyDefaults(cfg *Config) {
	if cfg.LogLevel == "" {
		cfg.LogLevel = "INFO"
	}
	if cfg.Timezone == "" {
		cfg.Timezone = "Asia/Shanghai"
	}
	if len(cfg.Schedule) == 0 {
		cfg.Schedule = []string{"0 12 * * *", "0 17 * * *", "0 0 * * *"}
	}
	if cfg.Claude.Bin == "" {
		cfg.Claude.Bin = defaultClaudeBin()
	}
	if cfg.Claude.TimeoutSec <= 0 {
		cfg.Claude.TimeoutSec = 300
	}
	if cfg.LarkCLI.Bin == "" {
		cfg.LarkCLI.Bin = defaultLarkCLIBin()
	}
	if cfg.Summary.MinNewEvents <= 0 {
		cfg.Summary.MinNewEvents = 5
	}
	if cfg.Summary.MaxCharsPerSession <= 0 {
		cfg.Summary.MaxCharsPerSession = 60000
	}
	if cfg.Summary.DefaultPrompt == "" {
		cfg.Summary.DefaultPrompt = defaultPrompt
	}
	if cfg.Summary.DailyPrompt == "" {
		cfg.Summary.DailyPrompt = dailyPrompt
	}
	if cfg.Summary.FeedbackLoopSignature == "" {
		cfg.Summary.FeedbackLoopSignature = feedbackLoopSignature
	}
	if cfg.Service.DisplayName == "" {
		cfg.Service.DisplayName = "Claude Summarizer"
	}
	if cfg.Service.Description == "" {
		cfg.Service.Description = "Daily summarization of Claude Code sessions, uploaded to Feishu."
	}
	if cfg.Run.MaxWorkers <= 0 {
		cfg.Run.MaxWorkers = 1
	}
	if cfg.Run.PerTriggerMaxSec <= 0 {
		cfg.Run.PerTriggerMaxSec = 1800
	}
}

func (c *Config) validate() error {
	if c.SessionRoot == "" {
		return fmt.Errorf("session_root must be set")
	}
	if c.StateFile == "" {
		return fmt.Errorf("state_file must be set")
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		return fmt.Errorf("invalid timezone %q: %w", c.Timezone, err)
	}
	return nil
}

// Location returns the parsed timezone for cron scheduling.
func (c *Config) Location() *time.Location {
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		return time.Local
	}
	return loc
}

// PromptText returns the v1 per-session prompt (deprecated; kept for back-compat).
func (c *Config) PromptText() (string, error) {
	if c.Summary.PromptFile != "" {
		data, err := os.ReadFile(c.Summary.PromptFile)
		if err == nil {
			return string(data), nil
		}
		// fall through to default on read error
	}
	return c.Summary.DefaultPrompt, nil
}

// DailyPromptText returns the daily by-theme summary prompt, preferring an
// external daily_prompt_file if set and readable, then an inline daily_prompt,
// then the embedded default. This is the prompt used in v2 daily mode.
func (c *Config) DailyPromptText() (string, error) {
	if c.Summary.DailyPromptFile != "" {
		data, err := os.ReadFile(c.Summary.DailyPromptFile)
		if err == nil {
			return string(data), nil
		}
		// fall through to inline/embedded default on read error
	}
	return c.Summary.DailyPrompt, nil
}

// EnsureParentDirs creates the parent directories of state and log files.
func (c *Config) EnsureParentDirs() error {
	for _, p := range []string{c.StateFile, c.LogFile} {
		dir := filepath.Dir(p)
		if dir == "" || dir == "." {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	return nil
}

// ApplyEnv sets each entry from c.Env on the current process environment.
// Used to propagate variables like CLAUDE_CODE_GIT_BASH_PATH to child processes
// (claude, lark-cli). Existing values are overwritten.
func (c *Config) ApplyEnv() {
	for k, v := range c.Env {
		_ = os.Setenv(k, v)
	}
}

func defaultClaudeBin() string {
	if runtime.GOOS == "windows" {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, ".local", "bin", "claude.exe")
	}
	return "claude"
}

func defaultLarkCLIBin() string {
	if runtime.GOOS == "windows" {
		appData := os.Getenv("APPDATA")
		if appData != "" {
			return filepath.Join(appData, "npm", "lark-cli.cmd")
		}
	}
	return "lark-cli"
}

const feedbackLoopSignature = "你是一名资深技术助理"

// defaultPrompt is the deprecated v1 per-session prompt. Kept so old configs
// that still reference prompt_file/default_prompt keep working if v1 mode is
// ever re-enabled; v2 daily mode uses dailyPrompt instead.
const defaultPrompt = `你是一名资深技术助理。下面给你一段 Claude Code 会话的**完整增量消息记录**（JSON Lines 解析后的对话，覆盖代码编写、答疑、问题分析、方案制定、思路梳理、事务处理等所有场景）。

请用**中文**输出一份**全局对话摘要**，结构化分点呈现，控制在 **800 字以内**。必须包含以下要素：

## 必须涵盖的 8 项内容

1. **最初诉求** —— 用户开局提的核心需求/目标，一句话。
2. **中途变更** —— 用户在对话过程中追加/调整/否决的要求。逐条列出；没有就写"无"。
3. **达成的结论** —— 双方最终确认的方案、设计、决策。
4. **已解决的问题** —— 已经完成、修复、交付的事项（要点列出）。
5. **遗留未处理事项** —— 待办、未确认、被搁置的问题。**明确标记** ⚠️。
6. **关键约束条件** —— 不可逾越的技术限制、外部依赖、用户偏好。
7. **重要细节** —— 不显眼但影响后续工作的信息（路径、版本、密码规则、特殊字符等）。
8. **方案与行动要点** —— 下一步具体要做什么、谁做、什么时候做。

## 写作规范

- **精简过滤**：剔除客套、重复、口头禅、确认性废话；只保留信息密度高的内容。
- **条理分点**：每项内容用要点列出，每条一句话，**不写长段落**。
- **矛盾标注**：如果发现前后需求/约束互相冲突，**单独用 ⚠️ 标记**并指出冲突点，**不要擅自裁决**。
- **客观陈述**：用"用户要求""方案是"这种客观口吻。
- **不照搬原文**：不要复述消息原文，只提炼要点。
- **如本段无实质内容**：输出"本段无实质性技术内容"一句话即可。

## 格式要求

直接输出 **Markdown**，不要包裹在代码块里。结构：

    ### 1. 最初诉求
    ### 2. 中途变更
    ### 3. 达成的结论
    ### 4. 已解决的问题
    ### 5. 遗留未处理 ⚠️
    ### 6. 关键约束条件
    ### 7. 重要细节
    ### 8. 方案与行动要点
    ### 📋 全局摘要（100 字以内的段落）

----
`

// dailyPrompt is the v2 daily by-theme prompt. Its opening line deliberately
// matches feedbackLoopSignature so the summarizer's own `claude -p` calls are
// still recognized and skipped.
const dailyPrompt = `你是一名资深技术助理。下面给你**今天（见顶部标注的日期）跨多个 Claude Code 会话的全部对话记录**，已按"项目 / 会话 / 时间"分组标注好。

请用**中文**输出一份**按主题归纳的当日总结**：把零散会话按**主题**聚类（主题名由你根据内容自动判定，例如"X 功能开发""Y 问题排查""环境/部署""杂项答疑"等），同一主题跨多个会话的内容要**合并**，不要按会话逐条罗列。全文控制在 **1200 字以内**。

## 必须做的事

1. **按主题聚类**：从内容里归纳出若干主题，每个主题一个小节。
2. 每个主题写清：**做了什么 / 结论 / 遗留未决**（遗留用 ⚠️ 明确标出，没有就写"无"）。
3. 文末给一段 **📋 当日全局摘要**（≤120 字），概括今天整体走向、关键决策、明天要跟进的事。

## 写作规范

- **跨会话合并**：同主题内容合并到一处，可注明涉及哪些项目/会话，但不要逐会话复述。
- **客观、精简、要点化**：剔除客套/重复/确认性废话；每条一句话，不写长段落。
- **矛盾/未决**：用 ⚠️ 标出，指出冲突点，**不要擅自裁决**。
- **不照搬原文**：只提炼要点，不复述工具调用细节，不复述消息原文。
- **如今日无实质性技术内容**（只有问候/确认/琐事）：输出"今日无实质性技术内容"一句话即可。

## 格式要求

直接输出 **Markdown**，不要包裹在代码块里。结构如下：

    ## 🧩 主题一：<主题名>
    - **涉及**：<项目/会话>（可选）
    - **要点**：…
    - **结论**：…
    - **遗留 ⚠️**：…

    ## 🧩 主题二：<主题名>
    …

    ## 📋 当日全局摘要
    <≤120 字的一段话>

----
`
