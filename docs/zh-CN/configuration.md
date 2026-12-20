[English](../configuration.md) | **简体中文**

# 配置

本文是 `config.yaml`、模型 profile、审批与安全设置、Skills、Hooks，以及原生提供商请求限制的参考文档。
最小配置见 [README](../../README.zh-CN.md#配置模型)。

## 配置文件与优先级

| 来源 | 路径 | 说明 |
| --- | --- | --- |
| 全局配置 | `~/.zotigo/config.yaml` | 首次运行 `zotigo` 时以模板形式创建。模板中没有 profile；CLI 创建模板后会退出，方便你添加 profile。 |
| 项目配置 | `<cwd>/zotigo.yaml`；若不存在，则为 `<cwd>/.zotigo/config.yaml` | 对在该目录中启动的会话，覆盖合并到全局配置之上。 |
| 环境变量 | `ZOTIGO_<KEY>`，例如 `ZOTIGO_DEFAULT_PROFILE` 或 `ZOTIGO_PROFILES.NAME.MODEL` | 最后应用。 |

Zotigo 没有内置的模型 profile，可用的 profile 就是全局和项目配置文件中定义的那些。
Desktop 和 Web 也可以在 **设置 → 模型配置**（**Settings → Models**）中编辑全局 profile，
写入的是 daemon 所在主机上的同一个文件。

大多数设置在会话 worker 启动时读取，因此修改文件后请新建会话。已有的 worker
会继续使用启动时的配置。

## 模型收藏

连接到同一个 daemon 的 Desktop、Web 和 Mobile 共享模型收藏。daemon 将列表保存在状态目录中，默认路径为 `~/.zotigo/model-favorites.json`。添加或取消收藏不会修改 `config.yaml`，也不会影响现有会话。新列表默认为空，可在设置中手动添加收藏。

## 主助手试用

可以直接描述要做的事。主助手根据对话和会话历史选择收件人，指代不清时可以追问。
你可以提供名称或 ID 帮助定位。消息里的文字不会锁定收件范围，请在任务看板核对实际去向。
后续纠正不会自动撤回已经接收或入队的工作。

在所选主机的**设置 → 主助手**启用，三个开关默认关闭。首次打开前可选择全局 Zotigo Profile 或 Codex 模型和思考档位，首次打开会创建专用项目、工作区和会话。同一运行时内可在主会话输入框旁换模型。

首次启用时，支持此功能的客户端预选**完全访问**，确认后主助手和它新建的会话可以直接运行工具。如需按需审批，请选择**自动**。升级、重启和切换运行时都会保留已有会话的权限。本地主助手可以向审批要求相同或更严格、提示配置完全一致的会话派发任务，目标按自己的权限执行。

主会话可在主助手设置中点**切换运行时**。普通工作区会话可从输入框旁的模型菜单选择另一运行时的模型，桌面端和 Web 端可从「自定义 → 切换运行时」进入，无需启用主助手。请先结束当前对话、审批、排队输入和后台终端。渠道会话以及仍有回调、监听或定时任务的普通会话暂不支持切换。

确认后等待交接完成。可见对话最多 8 条、每条不超过 1,200 字节、合计不超过 4,096 字节时直接交接，按 UTF-8 计。超出任一限制时，当前模型会先根据有限的对话内容生成摘要，产生额外用量。压缩失败时保留原运行时。

会话 ID、聊天记录、任务和用量保留。下次本地输入时，新模型会在 User Context 中收到对话和可用的摘要，可通过 `read_session` 回查原文。切换前的分叉点和模型缓存无法沿用。主助手的自动摘要和评估可分别跟随主会话，或独立选择模型。

普通会话仍可直接使用。本地用户可以要求主助手在已有或新项目下创建空工作区，发起工作，继续其他工作区内配置兼容的会话，或只跟进某个已有输入。

两种运行时都会收到主助手专用提示。可在专用工作区用 `memory/USER.md` 记录偏好、`memory/MEMORY.md` 索引长期记忆、`working/CURRENT.md` 记录当前目标、决定和未决事项。三个文件均可选。每份 UTF-8 文件最多读取 2,048 字节，超长会标注截断，跳过符号链接。文件内容会发送给主模型，请勿存放密钥。

本地对话只在记忆文件、任务状态和会话进度发生变化时追加相应上下文。删除文件后，下一轮本地对话会标记该条已失效，历史中仍可能保留旧内容。压缩后用最新状态、摘要和保留的原始对话重建上下文。增量更新不额外调用模型。普通会话继续使用原有的编码提示。

向主会话发送新的本地消息时，主助手可以看到当前 daemon 其他活跃工作区的近期对话节选，包括用户自己创建的会话。索引覆盖已完成、失败和中断的轮次，排除频道会话、归档会话和内部评估。查阅索引不会开启新一轮对话，也不会创建任务。首次出现、状态变化或查询匹配时，自动提供的节选和评估文字仅作本轮参考，可能包含私密文字，计入主模型输入。工具结果和助手回复仍可能引用这些内容。

主助手会区分最近一轮由谁发起、你是否中途参与，以及你最近一次发消息的时间。你直接在原会话里继续聊时，能查到的前一次委派会单独列出。新对话可以是另一件事，不会重开旧任务、触发额外评估或被当作已读回执。

可单独开启**自动更新会话摘要**。会话静置 30 秒后，摘要模型会收到上次摘要和有限的新增对话节选。摘要模型默认跟随主会话。开启时不批量补跑历史，关闭后保留已有摘要。每日用量单列摘要调用，按每轮首次注入的字节数估算上下文用量，每 4 字节计 1 个 token。同一轮有多次模型请求时可能重复使用。若服务意外退出，重启后会将未完成的摘要记在发起当天，标为中断，费用未知，不自动重试。

**在主会话提醒重要进展**默认关闭。先打开一次主会话，开启自动摘要，再单独打开此开关。仅处理开启后你在这台主机上直接发起的新对话和跟进。关闭自动摘要或主助手也会关闭提醒。再次启用时需要重新打开提醒，不会追发旧动态。

摘要模型可以在已有调用中标记新的阻塞、冲突或待决策事项。daemon 等待 30 秒，每批最多合并 4 条候选动态，交给**当前主会话模型**判断。输入包括会话名称、摘要、对话节选和近期主会话内容，可能含有隐私信息。即使摘要使用固定的 Profile，切换主模型也会改变接收这些数据的模型。每批额外调用一次，不提供工具。主模型可以保持静默，也可以在主会话空闲时留一条消息。每日用量中的「提醒判断」单独统计这部分消耗。

如果某条动态有更新、来源被归档或前台主会话已经收到相关上下文，整批提醒可能失效。其他尚未进入前台上下文的动态仍然保留。明确要求的任务汇报继续走原有委派和自动评估流程。曾经关联静默、条件汇报或已关闭任务的会话，以及仍有待处理任务的会话，可能不会触发主动提醒。

主助手的专用项目和工作区受删除保护，关闭功能后仍保留。已入队或已接收的委派会在重新校验权限后继续执行。合批评估中，无法读取的任务单独标记失败。只要有来源会话归档或删除，整批评估结论就不再自动带入主对话。用量页在有模型调用明细时单列原生子代理的 token，缺少明细时按已包含子代理的整轮用量统计。

### 跟进目标

每次委派或登记队列模式的监听默认各自创建任务。需要合并验收时，可以说「两份报告作为同一件事跟进，必须都有集成日志，缺材料时提醒我」。

在主对话里指明要修改哪个任务。修订会保留旧指令、回执和用量，旧结果不能满足新目标。需要重新派发时请明确说明。取消跟进或确认关闭不会停止已接收的工作，已发出的评估请求仍可能计费。升级前的回执仍可逐条查看。

任务看板展示最新目标、验收条件和关联会话。展开**版本记录与用量**可查看用户指令节选、执行轮次标识、外部回调内容和相关用量。主机会在任务历史中保存有限长度的用户文本。开启评估时，目标、验收条件和交接信息会发给评估模型，请勿写入密钥。左栏的数字提醒你查看待决定的事项和等待投递的汇报。核实后可请助手关闭任务。

主助手成功委派后，在监听额度内自动登记七天有效的监听。普通会话结束不会自动登记监听。默认只记录队列模式的结果，不调用评估模型或新建评估会话。单独开启自动评估后，仅新登记的任务参与评估，逐批创建独立的已归档会话。评估使用指定的全局 profile，默认跟随主会话，向该模型发送交接指令、事件及每个被监听会话最多四条近期对话节选，可能包含私密文字。评估会话无工具权限。可通过事务面板和触发器历史查看结论，实际成果仍需验收。

开启自动评估后，委派给新会话或已有会话的新任务默认在评估完成后汇报。可以要求「不用通知我」或「只有检查失败时才告诉我」。静默任务仍会评估。指定了条件时，只有评估模型明确确认命中才会汇报。使用默认汇报方式时，如果你在委派执行中已确认相同结果，评估模型可以跳过重复的成功汇报。这要求同一批次的每项工作都有可见的用户跟进原文。明确要求汇报或仍需你决策时，按原规则投递。每个符合条件的批次会在主会话中发一条消息。同一任务分批验收时，可能分别汇报各部分的结果。离开会话不影响投递，主会话忙碌时会等到空闲再发。待发消息在 daemon 重启后仍会投递，无需额外调用模型。评估未开启或未能完成时，请到看板查看。关闭或修订任务会取消旧版本的待发消息。

从设置中关闭主助手，入口、专用路由、摘要和评估一起停用。修改立即生效并跨重启保存。首次保存前，`ZOTIGO_MAIN_AGENT=1` 仅启用主助手。停用评估会尝试取消在途请求，已发出的调用可能收费。重开不会补评旧任务。项目和会话历史保留。已委派工作和普通定时任务仍按自身生命周期运行。

旧版 Codex 线程可能没有条件提醒参数。遇到这种情况，主助手应说明限制，要求按条件提醒的任务只更新看板。无条件汇报仍然可用。

修订任务时，未明确修改的汇报选择和条件会保留。监听期间若主助手权限或提示配置变化，看板仍可记录执行结果，但跳过评估和汇报。之后开启自动评估不会重新派发任务或补发历史结果。

## 模型 profile

```yaml
default_profile: gpt-5.6-sol
profiles:
  gpt-5.6-sol:
    provider: openai
    model: gpt-5.6-sol
    api_key: sk-...
    thinking_level: medium
    max_output_tokens: 65536
    context_window: 1050000
    safety:
      classifier:
        profile: gpt-5.6-luna        # 用于审核高风险工具调用的低成本模型
  gpt-5.6-luna:
    provider: openai
    model: gpt-5.6-luna
    api_key: sk-...
    thinking_level: low
    context_window: 1050000
  claude-opus-5:
    provider: anthropic
    model: claude-opus-5
    api_key: sk-ant-...
    thinking_level: high
    context_window: 1000000
  gemini-pro:
    provider: gemini
    model: gemini-3.0-pro-latest
    api_key: ...
  deepseek:
    provider: deepseek
    model: deepseek-v4-flash
    api_key: ...                     # base URL 和 Anthropic 兼容驱动已内置
```

这些模型 ID 只是示例。请使用提供商自己的模型列表中的 ID，例如
[OpenAI 模型指南](https://developers.openai.com/api/docs/guides/model-guidance?model=gpt-5.6)
和 [Claude 模型概览](https://platform.claude.com/docs/en/about-claude/models/overview)。

| 字段 | 含义 |
| --- | --- |
| `provider` | `openai`、`anthropic`、`gemini` 或 `deepseek`。ID 以 `gpt-5`、`o1`、`o3` 或 `o4` 开头的 OpenAI 模型使用 Responses API；其他 OpenAI 模型使用 Chat Completions。DeepSeek 使用 Anthropic 驱动，base URL 为 `https://api.deepseek.com/anthropic`。 |
| `model` | 提供商的模型 ID。 |
| `api_key` | 提供商 API key。 |
| `base_url` | 可选的端点覆盖，用于代理和兼容服务。 |
| `thinking_level` | 留空（使用提供商默认值）、`low`、`medium`、`high`，或 `disabled`（仅 Anthropic）。 |
| `max_output_tokens` | 输出上限。默认 `120000`，必须为正数。对应 Anthropic 的 `max_tokens`、OpenAI Responses 的 `max_output_tokens` 和 Gemini 的 `MaxOutputTokens`。`thinking_level` 不会改变显式设置的值。如果提供商不支持该上限，会在准备 profile 时报错。 |
| `context_window` | 以 token 计的上下文大小，用于上下文指示和压缩。默认 `200000`；对于这个值不正确的模型，请显式设置。 |
| `safety.classifier` | 见 [安全分类器](#安全分类器)。 |
| `params` | 提供商特定的选项，例如 `params.max_request_bytes`。 |

为了兼容，当 `max_output_tokens` 未设置时，Gemini profile 仍会读取旧的
`params.max_tokens`。新配置应使用顶层字段，它的优先级更高。

Codex 会话不使用这些 profile。它们使用 Codex 自己的登录和模型设置，
因此本页的默认值都不适用于 Codex 会话。

### 会话标题

无论会话由哪个客户端或飞书群创建，都由 daemon 自动命名：消息被接收后，先根据第一条消息起一个标题；
第一轮完成后，再结合回答重新生成一次，让标题更准确。你自己设置的标题，以及飞书群、分叉和定时任务设置的标题，都不会被替换。
Codex 会话也用同样的方式命名，并会把标题同步到 Codex 的会话（thread）名称。

```yaml
title_profile: gpt-5.6-luna          # 用来生成标题的 profile；默认使用 default_profile
```

`title_profile` 及其指向的 profile 只从全局配置文件读取。命名会在后台为每个会话运行，
因此项目配置文件无法把会话内容（或你的 API key）转发到其他端点。

每个会话最多发出两次低推理强度的短请求，建议选择一个小而快的 profile。
如果解析不到可用的 profile（例如主机上只使用 Codex），会话不会被命名，客户端会显示第一条消息。

## 审批模式

每个会话使用三种审批策略之一。客户端未指定时，daemon 默认使用自动模式。桌面、Web 和移动端新建普通会话时预选完全访问。ACP 会话以手动模式启动。

| 模式 | API 值 | 行为 |
| --- | --- | --- |
| 手动（Manual） | `manual` | 所有未被分类为安全的工具调用都需要审批。 |
| 自动（Auto） | `auto` | 每次调用都会被分级（`safe`、`low`、`medium`、`high`、`blocked`）。达到或超过 `review_threshold` 的调用会交给安全分类器，由它批准或询问你。 |
| 完全访问（Full access） | `bypass_permissions` | 运行所有已注册的工具，不做分级、快照或审批，包括工具本来会拦截的调用。 |

在 TUI 中，会话空闲时按 Shift+Tab 可循环切换 手动 → 自动 → 完全访问。
`zotigo --dangerously-skip-permissions` 会以完全访问模式启动会话。
该策略同样适用于恢复的待处理操作和派生的子 Agent。只在可以接受不受限制地执行工具的环境中使用完全访问。

### 安全分类器

```yaml
safety:
  classifier:
    enabled: true                    # 设为 false 则完全跳过分类器
    review_threshold: medium         # safe | low | medium | high | off
    profile: gpt-5.6-luna            # 分类器使用的 profile；默认为当前 profile
    timeout_ms: 20000                # 每次尝试的超时；小型推理模型通常需要 10-20 秒
    max_recent_actions: 6            # 作为上下文发送的此前 Agent 操作数量
    capture_raw_audit_context: false # 在审计日志中保存原始工具参数
    max_audit_context_chars: 1200    # 开启原始记录时每条的字符上限
```

这个配置块是可选的，上面的值即为默认值。它按 profile 设置，因此每个主模型都可以选择自己的审核模型。

## 网页搜索

只有当某个搜索后端配置了 key 时才会注册 `web_search`。支持 Tavily 和 DeepSeek；
见 [网页搜索后端](../web-tools.md)（英文）。`web_fetch` 始终可用。

## Skills

Skill 是包含 `SKILL.md` 的文件夹。Zotigo 从以下位置加载：

- Zotigo 自带的内置 Skills；
- `~/.agents/skills/`（用户级）；
- `<project>/.agents/skills/`（工作区级）。

系统提示中只放入索引（名称、描述、路径）。当你提到 `$skill-name`，或任务明显符合描述时，
模型才会读取完整的 `SKILL.md`。在 TUI 中，`/skills` 会重新扫描目录并列出 Skills。
连接旧版 daemon 时，可用 `/skills --reload` 强制刷新。用 `/<skill-name>` 调用某个 Skill。
旧的 `~/.zotigo/skills` 和
`~/.claude/skills` 目录不会被读取。

## 项目指令

会话工作目录中的 `AGENTS.md` 和 `CLAUDE.md` 会被加入系统提示，
同时加入的还有工作目录、平台、日期、时区以及会话或工作区的身份信息。

## Hooks

Hooks 在会话、轮次和工具事件发生时运行本地命令。配置文件为 `~/.zotigo/hooks.yaml`：

```yaml
version: 1
hooks:
  PreToolUse:
    - command: /usr/local/bin/check-tool
      args: ["--strict"]
      matchers: ["shell"]            # 工具名；"*" 匹配全部
      timeout_ms: 5000
  PostToolUse:
    - command: /usr/local/bin/log-tool
```

| 字段 | 含义 |
| --- | --- |
| 事件键 | `SessionStart`、`SessionEnd`、`TurnStart`、`UserPromptSubmit`、`TurnEnd`、`PreToolUse`、`PostToolUse` |
| `command`、`args` | 要运行的程序；必填。事件以 JSON 形式通过 stdin 传入。 |
| `agents` | 可选，handler 适用的 Agent 名称列表。 |
| `matchers` | 可选的匹配值：工具事件匹配工具名，会话事件匹配会话来源或结果。`UserPromptSubmit` 不允许设置。 |
| `timeout_ms` | 默认值：`PreToolUse` 为 5 秒，`PostToolUse` 为 10 秒，`SessionEnd` 和 `TurnEnd` 为 1.5 秒，其他为 3 秒。 |
| `async` | 不等待，直接运行。`PostToolUse` 默认为 true；`PreToolUse` 不允许设置。 |

`PreToolUse` hook 可以通过退出码 2 拦截调用（stderr 的第一段作为原因），
也可以输出一个 JSON 对象，例如 `{"decision": "deny", "reason": "..."}`。
`"allow"` 表示让调用继续走正常的审批策略。无效的 handler 会被跳过并记录日志，
不会导致其他 handler 失效。

## 原生提供商的请求大小限制

这些限制适用于原生的 `openai`、`anthropic`、`gemini` 和 `deepseek` 提供商，
不适用于 Codex 会话。

每个请求的序列化请求体预算为 24 MiB，与以 token 计的上下文窗口相互独立。
可以用 `params.max_request_bytes` 为某个端点覆盖这个值（65536 到 67108864 字节）。

用户消息和工具结果中的图片会在一份仅用于请求的副本上处理。
预览图每边最多 2048 像素、每张最多 1 MiB。较小的 PNG 保持无损；较大的预览可能转为 JPEG。
处理后的图片会被缓存，每个提供商实例最多 32 MiB。当较早的图片超过请求体预算的一半时，
它们会被替换为文本占位符，占位符保留消息和工具结果的结构以及原始路径。
当前用户轮次中的图片会被保留。持久化的历史记录和原始文件不会被修改，
因此这同样适用于恢复的旧会话。

最终请求体（包括工具、系统文本和 base64 数据）会在发送前检查。
遇到 HTTP 413 时，最多用更小的图片重试两次，且仅在尚未返回任何响应时重试。
如果当前输入仍然放不下，请求会失败，并提示你缩减输入；历史记录不会被清除。
远程图片 URL 和文件 ID 保持为引用，不会被下载。

## 多轮子 Agent

可以这样说“用 Zotigo 的 `review`
Profile 启动一个子 Agent 审查改动。修完问题后，请同一个子 Agent 再复查。”
Profile 需要在父会话中可用。升级后，请新建 Codex 会话以加载这些工具。

子 Agent 从任务描述开始，默认使用主 Agent 的工作目录。同一会话中，已完成的子 Agent
保留历次复审的上下文，空闲一小时后释放。调用者、工作区和审批设置相同时，
可用 `list_subagents` 查找之前的子 Agent，也可以用 `close_subagent` 主动释放。
daemon 重启后也无法恢复子 Agent。
复查时，主 Agent 用原来的 `subagent_id` 调用 `send_subagent_message`。
在工作区中，需要保留在会话列表、以后继续跟进的任务，可以用 `create_session` 创建独立会话，
之后用 `session_id` 调用 `send_session_message`。

工作区会话、独立会话（包括终端和 ACP 客户端）和已授权的频道会话统一用
`spawn_subagent` 启动子 Agent。频道子任务继承请求者身份和审批约束，工作目录
必须在绑定的工作区内。定时任务和触发器回调不能启动子任务。Codex 自带的子 Agent 仍可使用。

- 子 Agent 默认使用父会话的 Runtime。可以用 `workdir` 指定已有目录，支持绝对路径
  和相对父工作目录的路径。Profile 始终从父会话的配置读取。
- 默认模式是 `read_only`，需要编辑文件时可指定 `workspace_write`。
  子 Agent 沿用父会话的审批策略。扩大工作目录范围或执行需要确认的操作时，
  审批请求会出现在父会话里，并标明子 Agent 名称。只读 Codex 子任务不能提升沙箱权限。
- 默认情况下，主 Agent 等待结果，父轮次结束会取消未完成的子任务。在本地工作区用户轮次中，
  为 `spawn_subagent` 设置 `run_in_background: true`，首轮子任务可在父轮次正常结束后继续。
  每个会话单独预留 6 个后台报告名额，运行中的后台任务和待投递报告共用这些名额。
  名额用完时，请先读取结果或处理队列中的报告，再启动新的后台任务。
  用量统计会单独计算每个后台轮次。更改审批策略、绑定频道、归档或删除工作区前，
  请等待子任务结束或主动关闭它。
  若 `wait_subagent` 已返回结果，daemon 会取消待发送的通知。否则，daemon 会将后台结果
  排入父会话的消息队列。等待超时不影响通知。父轮次结束后子任务无法申请新审批。
  后续复用时默认在前台运行。频道、独立会话和委派任务不支持注册这种后台通知。
  如旧 Codex 线程没有新参数，请新建线程。
- 启动时的 `timeout_ms` 设置每轮执行时限，包括等待审批的时间，默认 30 分钟，
  最长 60 分钟。`wait_subagent` 的
  `timeout_ms` 只控制本次等待时间，等待超时后子任务继续执行。

## 子 Agent 报告

每轮成功后，完整报告都会保存到父工作区的
`artifacts/subagent-reports/<内容哈希>.md`。独立会话以父会话的工作目录为根目录。
子任务的工作目录不影响报告位置。
`wait_subagent` 会返回 `report_path`。如果保存失败，它会返回 `report_error`，
仍可在下一轮开始或子任务关闭之前分页读取报告。

## 可观测性

Langfuse 追踪默认关闭，需要启用并同时提供两个 key：

```yaml
observability:
  langfuse:
    enabled: true
    host: https://cloud.langfuse.com   # 默认值
    public_key: pk-...
    secret_key: sk-...
```

在启动进程前设置 `ZOTIGO_DEBUG=1`，可以输出详细的 Agent 和提供商日志。
对于已安装的 daemon，在 `PREFIX/config/daemon.env` 中加入 `export ZOTIGO_DEBUG=1`
然后重启。诊断日志见 [安装](installation.md#本地诊断日志)。

## 飞书群会话

机器人设置可指定新会话的默认运行时，选择 Zotigo 配置，或 Codex 模型和思考强度。工作区别名可以覆盖机器人默认值，群设置可以覆盖别名。三层均继承时使用工作区默认 Zotigo 配置。绑定已有会话时沿用该会话的运行时。

机器人所有者可以在群里 @ 机器人并使用以下命令。

| 命令 | 行为 |
| --- | --- |
| `/bind oncall shared` | 绑定别名指向的工作区，普通群的顶层 @ 共用一个会话。 |
| `/allow all`、`/allow owner` | 允许已绑定群的所有成员触发 Zotigo，或收回至仅应用所有者。下一条消息起生效，已有话题也适用。 |
| `/bind oncall topic` | 每个话题单独开会话，是首次绑定工作区的默认模式。飞书话题群只支持这种模式。 |
| `/mode`、`/mode shared`、`/mode topic` | 查看或切换新对话的模式。在同一工作区，回复已绑定话题会继续原会话，切回共享模式会接回上次的共享会话。 |
| `/new` | 在共享模式群的主聊天里重置空闲的共享会话。下次有效 @ 时创建新会话，旧会话历史和已绑定话题仍然保留。 |
| `/model` | 查看当前运行时可用的模型。Zotigo 可切换配置，Codex 可切换模型和思考强度。 |

如果在回复中 @ 机器人创建了会话，后来以这条回复开启飞书话题，话题内的追问会沿用该会话。原消息下的回复也能继续使用它。
