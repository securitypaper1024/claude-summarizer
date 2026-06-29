# Claude Code → 飞书会话总结服务

一个常驻后台的 Go 程序，每天 **12:00 / 17:00 / 00:00**（本地时区）自动扫描所有 Claude Code 会话，把**当天**跨所有项目/会话的内容按事件时间戳归到同一天，调用 `claude -p` **按主题归纳**成一篇总结，并写入飞书文档（**一天一个文档**）。

## 特性

- **一天一文档**：同一天所有会话合并成一篇飞书文档，按主题（而非按会话）归纳
- **按主题整篇重写**：每次触发用当天最新内容**覆盖整篇**（`docs +update --command overwrite`），文档数不会膨胀
- **精确跨天归属**：按事件时间戳的本地日期分桶，23:58 的对话归当天、00:05 的归新一天
- **省调用**：内容未变（sha256 命中）则跳过，不重复调 claude、不覆盖
- **全量扫描**：默认覆盖 `~/.claude/projects/` 下所有项目，无需逐个配置
- **三种运行模式**：前台调试（`run`）、单次执行（`once`）、Windows 服务（`install`）

> 注：早期版本（v1）是「一会话一文档 + 追加章节」。切换到 v2 后，旧 per-session 文档保留不动；从切换之日起按天产出新文档（`state.json` 里 `daily_first_date` 记录起始日）。

## 环境要求

- Go 1.21+
- Claude Code CLI（`claude`，已用 OAuth 登录）
- lark-cli（`lark-cli auth login` 已用飞书账号登录）

## 编译

```bash
cd claude-summarizer
go build -o claude-summarizer.exe .
```

## 配置

复制示例配置：

```bash
cp config.yaml.example config.yaml
```

按你机器的实际情况修改：

| 字段 | 说明 |
|------|------|
| `session_root` | Claude Code 会话存储目录，默认 `C:/Users/<your-user>/.claude/projects` |
| `state_file` | 状态文件路径，记录 `sessionId → docToken` 映射 |
| `log_file` | 日志路径 |
| `schedule` | cron 表达式数组，默认 12:00 / 17:00 / 00:00 |
| `timezone` | 调度时区，默认 `Asia/Shanghai` |
| `claude.bin` | `claude.exe` 绝对路径 |
| `lark_cli.bin` | `lark-cli.cmd` 绝对路径 |
| `summary.min_new_events` | 当天跨所有会话的对话事件数阈值，少于则跳过当天文档 |
| `summary.daily_prompt_file` | 每日总结 prompt 文件（按主题归纳；外置便于调优） |

## 命令

```bash
# 单次执行（调试用，跑完就退出）
claude-summarizer.exe once --config config.yaml

# 只处理某个会话
claude-summarizer.exe once --session <session-id> --config config.yaml

# 前台常驻（cron 调度）
claude-summarizer.exe run --config config.yaml

# 注册为 Windows 服务（推荐）
claude-summarizer.exe install --config config.yaml --user <your-user> --password ******
claude-summarizer.exe start

# 卸载
claude-summarizer.exe stop
claude-summarizer.exe uninstall
```

## 关于 Windows 服务的身份

⚠️ **关键**：Windows 服务默认以 `LocalSystem` 身份运行，**访问不到当前用户的 Windows Credential Manager**，这会导致：

- `claude -p` 找不到 OAuth token → 401
- `lark-cli` 找不到飞书 token → 403

**必须**在 `install` 时指定当前用户：

```bash
claude-summarizer.exe install --config config.yaml --user .\<your-user> --password ******
```

如果你不想输密码（也不需要 service），用任务计划程序 + `run` 模式即可：

```bash
# 登录时启动，无需密码
schtasks /Create /SC ONLOGON /TN "ClaudeSummarizer" /TR "\"C:\path\to\claude-summarizer.exe\" run --config C:\path\to\config.yaml"
```

## 飞书文档结构

**一天一个文档**：每天的总结是飞书 wiki 里的一个独立文档。

- 文档标题：`Claude 每日总结 · 2026-06-29`
- 文档 body：顶部一行元信息 + 按主题归纳的正文，每次触发用最新内容**整篇覆盖**。例如：
  ```
  > 📅 2026-06-29 · 涉及 4 个会话 · 更新于 17:00 · 覆盖生成

  ## 🧩 主题一：Claude Summarizer 重构
  - 涉及：go/claude
  - 要点：改为每日一文档、按主题归纳……
  - 结论：runner 两阶段重写、加 overwrite
  - 遗留 ⚠️：迁移历史文档

  ## 🧩 主题二：……
  …
  ## 📋 当日全局摘要
  ……
  ```
- 文档归属到 `lark_cli.wiki_space_id` 指定的知识库（与 v1 一致）。

## 归档到飞书知识库（Wiki）

为了避免总结文档散落在云空间根目录，可以把它们自动归档到一个专门的 Wiki 知识库。配置 `lark_cli.wiki_space_id` 后，每次创建新文档会自动 `wiki +move` 到该知识库。

**一次性创建知识库**：

```bash
lark-cli wiki +space-create --as user \
  --name "Claude Code 会话总结" \
  --description "Claude Summarizer 自动生成的会话总结归档"
# 输出里记下 space_id，例如 <your-wiki-space-id>
```

**填入 config.yaml**：

```yaml
lark_cli:
  bin: "C:/Users/<your-user>/AppData/Roaming/npm/lark-cli.cmd"
  wiki_space_id: "<your-wiki-space-id>"   # 留空 = 文档留在云空间根目录
```

**已存在文档的批量归档**（如果之前没配 wiki_space_id 已经生成过一批文档）：

```bash
# 从 state.json 取所有 doc_token，循环调用 wiki +move
lark-cli wiki +move --as user \
  --obj-token <doc_token> --obj-type docx \
  --target-space-id <wiki_space_id>
```

Move 成功后，state.json 里对应 session 的 `doc_url` 会自动更新为 `/wiki/<node_token>` 形式（下次程序 append 时仍用原始 doc_token，飞书 wiki 节点和 docx 共享同一底层对象）。

## 状态文件示例

`state.json`（v2）：

```json
{
  "version": 2,
  "last_run_at": "2026-06-29T17:00:10+08:00",
  "daily_first_date": "2026-06-29",
  "daily_docs": {
    "2026-06-29": {
      "date": "2026-06-29",
      "doc_token": "<doc_token>",
      "doc_url": "https://my.feishu.cn/wiki/<node_token>",
      "hash": "a1b2c3...",
      "last_regenerated_at": "2026-06-29T17:00:08+08:00",
      "summarized_count": 2
    }
  },
  "sessions": {
    "<session-id>": {
      "session_id": "<session-id>",
      "project_dir": "G--code-go-claude",
      "last_event_idx": 42,
      "feedback_loop": false,
      "doc_token": "（v1 遗留，不再使用）"
    }
  }
}
```

- `daily_docs[date]`：每个日期一个飞书文档（token + 上次内容的 sha256，用于跳过未变内容）。
- `daily_first_date`：首次运行 v2 的日期；早于它的日期不补建每日文档（旧 per-session 文档保留）。
- `sessions`：保留每会话进度（`last_event_idx` 仍推进、`feedback_loop` 标记），但 `doc_token` 等字段在 v2 下已废弃。

## 调试

```bash
# 查看实时日志
Get-Content -Wait C:\Users\<your-user>\.claude-summarizer\logs\run.log

# 检查 lark-cli 认证
lark-cli auth status

# 检查 claude 是否能跑
claude -p "say hi"

# 临时把 schedule 改成每分钟测试 cron
# schedule: ["* * * * *"]
```

## 项目结构

```
.
├── main.go                       # 入口 + 子命令分发
├── internal/
│   ├── config/                   # YAML 配置加载
│   ├── session/                  # 扫描 + JSONL 解析
│   ├── store/                    # state.json 持久化
│   ├── summarize/                # 调用 claude -p
│   ├── feishu/                   # 调用 lark-cli docs (create / append / overwrite)
│   ├── runner/                   # 每日按天收集 + 按主题重写 + cron 调度
│   └── service/                  # Windows service 集成
├── config.yaml.example
├── prompts/daily.md              # 每日按主题归纳 prompt（v2）
├── prompts/summary.md            # 旧 v1 单会话 prompt（保留参考）
└── README.md
```

## 不在本期范围

- Anthropic API 直连（目前用 `claude -p` shell 调用复用 OAuth）
- 超长会话的分段总结 + map-reduce 合并
- 飞书文档富 block（callout / grid / 画板），目前用 Markdown
- Web UI
