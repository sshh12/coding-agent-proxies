# coding-agent-proxies

**Use Claude Code and Codex without thinking about what pays for them.**

`claude-auto` and `codex-auto` are the normal Claude Code and Codex, with one difference: for every
request, a small program on your computer picks what pays. Your subscription's included usage goes first. When
that runs out, your API keys take over, up to monthly budgets you set. The conversation just goes on.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/overview-dark.png">
  <img alt="The dashboard: what pays right now, and how much is left of every subscription and API budget" src="docs/images/overview-light.png">
</picture>

<sub>All pictures show example data.</sub>

## What you get

* **No more stopping at a limit.** When your weekly Fable limit is reached, the next Fable request uses an API
  budget, while Opus stays on your subscription. When the limit resets, so does this.
* **Budgets for API keys.** Give one key, or several together, an amount per month. When it is used up,
  the next key takes over.
* **Any number of accounts.** Add all your Claude and ChatGPT subscriptions, and move a conversation from one to
  another with a single key press.
* **One place to see everything.** A dashboard and a desktop widget show what is left, what it cost, and when
  you would run out.
* **Nothing new to learn.** All the usual options work (`claude-auto --resume`, `codex-auto exec ...`), with your
  own settings, MCP servers, plugins and conversation history.

## In the terminal

```
> claude-auto
claude-auto ▸ Using Work Claude: included usage first, then the Main API budget

  ... Claude Code, as always ...

claude-auto ▸ This session on Work: API budget: Main, 5 requests, $0.84 · Included usage, 42 requests ($3.10 at API prices)
```

When your subscription is used up and another account still has room, you get the choice as you start or exit:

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

This builds everything, puts the commands on your PATH, finds your logins and starts the widget. Then open a new
terminal:

```powershell
claude-auto      # or codex-auto
cap ui           # the dashboard. Add API keys and budgets on its API Keys tab
```

It is useful without any API key, too: you still see all your limits and usage. To update, run `git pull` and the
install script again. Open sessions keep working.

macOS and Linux: the code for the commands and the dashboard is there, but it hasn't been tested, and there is no
installer or widget.

## What pays for a request

1. **Included usage** of the subscription your session runs on.
2. **API budgets**, once that subscription is used up *for that model*. Your keys pay in the order you put them in,
   each until its budget is used up.
3. **Usage credits**, the subscription's own paid extra usage, only when nothing above is left and you have
   turned them on with the provider.

Steps 2 and 3 can each be turned off in the dashboard. A session never changes to another account by itself.

Limits are read from the providers' own numbers: 5-hour, weekly, and per model. Early resets, promotions and a
new plan are picked up from there, so there is nothing about your plan to set up.

## The dashboard

`cap ui` opens it. The **Usage** tab shows how far along every weekly limit and budget is, and where it is
heading:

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

Right-click the widget to choose the account for new sessions, open the dashboard, or change **Start with Windows**.

### Accounts

The install script finds your logins (`~/.claude`, `~/.claude-work`, `~/.codex`, ...).
On the **Subscriptions** tab you can choose the default account for each tool, edit its display name and add
aliases for `--account` and `cap use`. Press Enter or click **Add** for each alias, then **Save**. Aliases ignore
case. Each account keeps its original ID as a permanent alias.

```powershell
cap accounts                    # list them
cap use home                    # start new sessions there
claude-auto --account home      # only this session
```

To add a second Claude account, sign in with a folder of its own, then let `cap` find it:

```powershell
$env:CLAUDE_CONFIG_DIR = "$HOME\.claude-work"; claude
cap accounts detect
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
claude-auto ─┐
             ├──► local proxy (127.0.0.1:8484) ──► Anthropic or OpenAI
codex-auto ──┘     │                               with your subscription's login
                   │                               or with one of your API keys
                   ├─ picks what pays
                   ├─ passes the answer on as it arrives
                   └─ notes the tokens and the cost
```

The two commands start the real Claude Code or Codex and point it at the **local proxy**, a background program that
starts by itself. It reads the limits from every response. When a request can't be paid one way, it tries the next, always
before an answer has begun. It is a single Go program, and `cap` (short for coding agent proxies) is the command that
manages it.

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

* [Details](docs/details.md): exact rules, all commands and settings, monthly credits, prices, running it on a server,
  removing it, tests
* `cap` without anything after it lists every command
* Some rules for reading limits were adapted from CLIProxyAPI, T3 Code and teamclaude, and prices come from LiteLLM. See
  [NOTICE](NOTICE)

## License

[MIT](LICENSE)
