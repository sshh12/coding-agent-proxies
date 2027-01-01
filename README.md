# coding-agent-proxies

**Use Claude Code and Codex without thinking about what pays for them.**

`apx claude` and `apx codex` launch the usual Claude Code and Codex through a local proxy.
By default, the proxy uses your subscription first, then switches to eligible API funding up to the
budgets you set. You can change the order for a project, a model or an entire account.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/overview-dark.png">
  <img alt="The dashboard: what pays right now, and how much is left of every subscription and API budget" src="docs/images/overview-light.png">
</picture>

<sub>All pictures show example data.</sub>

## What you get

* **Fallback by model.** If Fable hits its weekly limit, its next request can use an API budget while Opus
  stays on your subscription. Fable returns to included usage when its limit resets.
* **Budgets for API keys.** Give one key, or several together, an amount per month. When it is used up,
  the next key takes over.
* **Any number of accounts.** Add all your Claude and ChatGPT subscriptions, and move a conversation from one to
  another with a single key press.
* **One place to see everything.** A dashboard and a desktop widget show what is left, what it cost, and when
  you would run out.
* **Nothing new to learn.** All the usual options work (`apx claude --resume`, `apx codex exec ...`), with your
  own settings, MCP servers, plugins and conversation history.

## In the terminal

```powershell
apx claude --account work --resume
apx codex exec "Summarize this repository"
apx codex resume --last
```

`claude-auto` and `codex-auto` are aliases for `apx claude` and `apx codex`. Both forms accept the same
arguments and return the same exit code. Existing scripts work as before.

```
> apx claude
apx claude ▸ Using Work Claude: included usage, then Main API budget

  ... Claude Code, as always ...

apx claude ▸ This session on Work Claude: API budget: Main, 5 requests, $0.84 · Included usage, 42 requests ($3.10 at API prices)
```

When your subscription is used up and another account still has room, the launcher offers a handoff after exit.

```
Work's weekly limit is used up until Wed 12:00 AM. Home has included usage left (41% used).
Press s to continue this conversation on Home, or any other key to quit:
```

## Install

You need Windows, [Go](https://go.dev/dl/) 1.27 or newer, and Claude Code or Codex (or both), signed in.

```powershell
git clone https://github.com/sshh12/coding-agent-proxies
cd coding-agent-proxies
powershell -ExecutionPolicy Bypass -File scripts\install.ps1    # add -NoWidget to skip the widget
```

The installer adds the commands to your PATH, finds your logins and starts the widget. Try these commands
in a new terminal.

```powershell
apx ui           # add keys and budgets on the API Keys tab
apx claude       # start Claude Code
apx codex        # start Codex
```

You can track subscription limits and usage without adding API keys. To update, run `git pull` and the
install script again. Open sessions keep working.

The commands and dashboard are untested on macOS and Linux. The installer and widget require Windows.

## What pays for a request

For a new session, apx prefers the login last used in this project if it has room without risking paid overage.
Otherwise it picks the login for that tool with the most room across the applicable limits. Use `--account NAME`
to override the starting login for one session. The live payment rules still apply. By default, resuming by
conversation ID keeps the login with the latest copy.

The starter rules try these sources in order on every model request.

1. **Included usage** on the session's subscription.
2. **Monthly API credit** for eligible Claude print and SDK requests.
3. **API budgets** with a usable key for this provider, in key order.
4. **Paid usage credits** on the session's own plan, if enabled and no other plan offers a handoff.

Near a limit that could trigger a paid overage, API funding goes first. A live session keeps its login.
The proxy reads five-hour, weekly and model-specific limits from the provider and picks up resets automatically.

### Customize routing

Open **Overview → Routing rules** to edit and preview the policy. `start` picks a login, `live` decides
what pays for each request and `handoff` picks an account to offer when you exit. Moving the conversation
requires confirmation. The first matching line for each eligible source sets its priority.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/routing-dark.png">
  <img alt="Starter routing rules with syntax highlighting and a preview for simulating a plan limit" src="docs/images/routing-light.png">
</picture>

For example, put this line first under `live` to prefer the `company` budget for one project once the
subscription reaches 95% usage. The remaining rules still apply if that budget can't pay.

```text
  api_budget if project = "Client App" and budget = company and plan_remaining <= 5%
```

Use the project name from **Usage → Group chart & table by → Project**. `by project` ranks logins by
history in the current checkout, so two folders with the same name can have different preferred logins.

You can also test a draft from the terminal. Preview uses local readings and sends no model requests.

```powershell
apx limit                       # IDs and balances for each budget
apx routing show | Set-Content -Encoding utf8 original.txt
Copy-Item original.txt routes.txt
# Edit routes.txt, then check the draft before applying it.
apx routing check routes.txt
apx routing preview claude --rules routes.txt --account work --exhausted
apx routing preview claude --rules routes.txt --print
apx routing preview codex --rules routes.txt --project .
apx routing preview codex --rules routes.txt --project-name "Client App" --exhausted --budget-left company=25
apx routing apply routes.txt --if-current original.txt
```

`--budget-left` simulates a dollar balance for one preview. Repeat it to test several budgets together.
`--if-current` protects changes someone saved while you were editing.

See the [rule reference](docs/details.md#routing-rules) and [six complete examples](docs/routing-examples.md)
for API-first routing, project-specific accounts and reserving part of a shared budget. Clients that connect
directly with a proxy token use API key order separately.

## The dashboard

Run `apx ui` and open **Usage** to see each weekly limit and budget alongside its projected usage.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/limits-dark.png">
  <img alt="A chart per subscription and budget with the amount used, the limit, and the expected pace" src="docs/images/limits-light.png">
</picture>

Hover over a run-out estimate or focus it with the keyboard for the local time. The estimate assumes your recent
pace continues. The session count includes sessions with requests in the last 30 minutes.

The chart below opens on **Value** at API prices, including usage covered by subscriptions and sessions from
plain `claude` and `codex`. **Cost** shows what you spent. Choose a range such as year to date or the past year,
then switch between daily, weekly, monthly, quarterly and yearly totals. Grouping applies to both the chart and
the table underneath.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/chart-dark.png">
  <img alt="Usage per day, stacked by subscription and budget" src="docs/images/chart-light.png">
</picture>

## Widget, accounts and keys

<img align="right" width="300" alt="The widget: a small panel with every limit and budget" src="docs/images/widget.png">

### The widget

A small panel for your desktop, with a ring in the system tray. It shows the same limits and budgets as the
dashboard, when they reset, and what is paying right now.

Use **Windows widget** next to **Theme** in the dashboard to turn the panel and tray icon on or off.
Turning it off also pauses automatic startup. Turning it back on restores your previous **Start with Windows** choice.

Right-click the widget to open the dashboard or change **Start with Windows**.

### Accounts

The install script finds your logins (`~/.claude`, `~/.claude-work`, `~/.codex`, ...).
On the **Subscriptions** tab you can edit display names and add aliases for `--account`.
Press Enter or click **Add** for each alias, then **Save**. Aliases ignore
case. Each account keeps its original ID as a permanent alias.

```powershell
apx accounts                   # list them
apx claude --account home      # only this session
```

To add a second Claude account, sign in with a folder of its own, then let `apx` find it:

```powershell
$env:CLAUDE_CONFIG_DIR = "$HOME\.claude-work"; claude
apx accounts detect
```

Every account has its own settings, such as the permission mode and your skills. **Sync settings** in the dashboard copies one
account's to the others, so a conversation behaves the same after it moves.

### API keys and budgets

| Budget | Per month | Keys |
| --- | --- | --- |
| Main | $500 | `main-claude` (Anthropic), `main-chatgpt` (OpenAI) |
| Side project | $100 | `side-claude` (Anthropic) |

Here Claude requests are paid by `main-claude` until Main is used up, then by `side-claude`. The API credit that
comes with some Claude plans can be a budget as well: it follows the credit's own dates and only pays
for what Anthropic lets it cover.

<br clear="right">

## How it works

```
apx claude ──┐
             ├──► local proxy (127.0.0.1:8484) ──► Anthropic or OpenAI
apx codex ───┘     │                               with your subscription's login
                   │                               or with one of your API keys
                   ├─ picks what pays
                   ├─ passes the answer on as it arrives
                   └─ notes the tokens and the cost
```

The two commands start the real Claude Code or Codex and point it at the **local proxy**, a background program that
starts by itself. It reads the limits from every response. When a request can't be paid one way, it tries the next, always
before an answer has begun. The `apx` command (short for Agent Proxy) manages it.

If you upgrade a Windows installation that already has `cap`, the installer keeps that command working
for existing scripts. Both commands use the same settings and history.

**Your data stays with you.**

* Everything runs on your computer. The local proxy only accepts connections from this computer.
* It talks to Anthropic and OpenAI, and once a day to GitHub for a public price list. There is no telemetry.
* It keeps token counts, costs, times and folder names. It doesn't keep your prompts or the answers.
* API keys are in `secrets/keys.json`, which only your Windows user can read. They are never passed to Claude Code, Codex or the
  commands they run.
* Your logins stay with Claude Code and Codex. The local proxy passes them on, only to the provider they belong to. It never
  copies or renews them.

## Good to know

* **This is for one person's own accounts, at your own risk.** Your subscriptions are only used by the official programs, with the
  login they send. Whether a subscription may be used through a proxy is up to Anthropic and OpenAI, and tools that pool
  accounts have had accounts blocked. This project isn't connected to either company.
* **Claude Code's Remote Control doesn't work** in these sessions. Use plain `claude` for those.
* A budget can go over by the last request of each open session, because a cost is only known when the answer
  is finished.
* The providers' usage pages aren't documented, so an update could change them. Choosing what pays then goes by the limits in each
  response.

## More

* [Details](docs/details.md) covers routing, commands, settings, monthly credits, prices, server setup, removal and tests.
* `apx` without anything after it lists every command
* Some rules for reading limits were adapted from CLIProxyAPI, T3 Code and teamclaude, and prices come from LiteLLM. See
  [NOTICE](NOTICE)

## License

[MIT](LICENSE)
