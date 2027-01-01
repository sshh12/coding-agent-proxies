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

When your subscription is used up and another account still has room, the launcher offers to continue there on exit.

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

**Upgrading from version 3 of the routing configuration** requires a one-time policy replacement.
Export the old rules with `apx routing show` before upgrading. Port your preferences to a Starlark file
and pass `-RoutingPolicy .\routes.star` to the installer. To explicitly choose the starter policy,
pass `-RoutingPolicy .\internal\routing\default.star`. The installer checks the file before stopping the proxy.

**Updating an earlier Starlark policy** that uses the short name `included` requires a rename.
Export it with `apx routing show | Set-Content -Encoding utf8 routes.star`. Change the payment
field to `ctx.included_subscription_usage` and use `"included_subscription_usage"` in eligibility
checks and payment source comparisons. Pass `-RoutingPolicy .\routes.star` to the installer.

The commands and dashboard are untested on macOS and Linux. The installer and widget require Windows.

## What pays for a request

The [starter policy](internal/routing/default.star) picks a subscription for each new session.
Within the best available group, it prefers the subscription last used in this checkout, then the one
with the most included usage left. `--account` overrides that choice. Resuming an existing conversation
keeps its login when known.

Each request tries included usage, eligible monthly API credit, regular API budgets in key order,
then the subscription's paid usage credits. With paid extras enabled, API funding moves ahead of
included usage near a limit. If another subscription has room when yours runs out, the starter policy
skips paid extras and offers to continue there on interactive exit. Switching requires confirmation.

### Customize routing with Starlark

Open **Overview → Routing policy**. Edit a draft, then choose **Explain** to see the decision and
the lines that ran. **Simulate subscription limit** tests what happens when included usage runs out.
Saving changes the next request, including in open sessions.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/routing-dark.png">
  <img alt="Starlark policy editor with numbered lines, preview controls and an Explain button" src="docs/images/routing-light.png">
</picture>

* `start(ctx)` chooses the login. `ctx.subscription_last_here` holds the last subscription used here.
* `live(ctx)` orders the eligible ways to pay. A live request always keeps its login.
* `offer_on_exit(ctx)` chooses an optional subscription to offer on exit. It runs before `live`
  so `ctx.exit_subscription` can guide payment choices. The starter policy offers a switch only
  after exhaustion. You can change that condition.

Use `s.eligible("included_subscription_usage")` to check for confirmed allowance on a subscription.
In `live`, `ctx.included_subscription_usage` lets the current login try its included allowance even
if readings are missing. Paid extras are separate under `ctx.usage_credits`.

For example, to prefer a project budget at 95% usage, add these lines just inside `live(ctx)`
in the starter policy. Use the project name from **Usage** and a budget ID from `apx limit`.

```python
    if ctx.project == "Client App" and (ctx.subscription.used or 0) >= 95:
        company = [b for b in ctx.api_budgets if b.id == "company"]
        if company:
            return company + ctx.included_subscription_usage
```

To refer to a budget by display name, define `COMPANY = budget_id("Company")` at the top of
the file and use `b.id == COMPANY`. The proxy resolves the name when the policy loads, even if
the budget is currently exhausted. Missing or ambiguous names fail validation.

The CLI can check a draft, explain it for a checkout and test hypothetical balances without
sending model requests or changing real usage.

```powershell
apx routing show | Set-Content -Encoding utf8 original.star
Copy-Item original.star routes.star
# Edit routes.star, then check both providers.
apx routing check routes.star
apx routing explain claude --rules routes.star --project .
apx routing preview codex --rules routes.star --exhausted
apx routing explain claude --rules routes.star --project-name "Client App" --exhausted --budget-left company=25
apx routing apply routes.star --if-current original.star
```

See the [policy reference](docs/details.md#routing-rules) and [six complete examples](docs/routing-examples.md)
for API-first routing, project-specific accounts and budgets, load balancing and spending reserves.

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
