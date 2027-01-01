# Details

The [README](../README.md) is the place to start. This page has the exact rules, all commands and all settings.

* [Words](#words)
* [What pays, exactly](#what-pays-exactly)
* [Routing rules](#routing-rules)
* [Accounts](#accounts)
* [The same settings on every account](#the-same-settings-on-every-account)
* [API keys and budgets](#api-keys-and-budgets)
* [A subscription's monthly API credit](#a-subscriptions-monthly-api-credit)
* [What is counted](#what-is-counted)
* [Commands](#commands)
* [Settings](#settings)
* [Prices](#prices)
* [How sessions are connected](#how-sessions-are-connected)
* [Known issues](#known-issues)
* [Running it on a server](#running-it-on-a-server)
* [Removing it](#removing-it)
* [Tests](#tests)

## Words

* **Included usage**: what your Claude or ChatGPT subscription covers. It has limits that reset.
* **API budget**: an amount per month that one or more of your API keys may spend.
* **Usage credits**: a subscription's own paid extra usage, if you turned that on with the provider.
* **The local proxy**: the background program on this computer that every session goes through.

## What pays, exactly

The starter rules prefer included usage, eligible monthly API credit, ordinary API budgets, then the
session's own paid usage credits. The proxy reevaluates the live rules for each model request.

* Limits are read from every response and from the page behind `/usage`, every 5 minutes. A limit can be for 5 hours, a week,
  all models or one model. New kinds are shown too.
* Resets, early resets, upgrades, downgrades and promotions (such as double usage for a few weeks) are picked up from those
  same numbers.
* With usage credits turned on, a subscription bills the request that crosses 100%. So API keys go first from 98% of a 5-hour
  limit and 99% of a weekly one.
* Claude's fast mode is never part of a subscription, so those requests start with your API budgets.
* A key that is refused, out of money or can't use a model is passed over for the next one.
* Short "slow down" replies are waited out. They don't count as a used-up subscription.
* Once a provider has begun to answer, a request is never sent again somewhere else.

**Live sessions keep their login.** If another subscription has room and API funding runs out, the starter rules
stop before spending usage credits. After an interactive session exits, press **s** to reopen the conversation
on the offered account. The launcher can also offer that switch while API funding remains available.
A one-shot command shows how to rerun with `--account` if another subscription has room and no source can pay.
If the local proxy dies, an open session starts it again within seconds.

When resuming by conversation ID, the launcher uses the login with the most recently updated local copy.
For an unnamed resume such as `--continue` or `resume --last`, it uses the latest known login for the project
when available and lets the CLI choose from its history. A resume copies a transcript between login folders
only when you explicitly select an account or confirm a switch.

## Routing rules

The dashboard and CLI share one Starlark policy. Open **Overview → Routing policy** to edit,
preview, explain and save it. The policy controls sessions launched with `apx claude` or `apx codex`
and their aliases. Direct requests using a client token follow the configured API key order.

### Test a policy

```powershell
apx routing show | Set-Content -Encoding utf8 original.star
apx routing default | Set-Content -Encoding utf8 starter.star
Copy-Item original.star routes.star
# Edit routes.star before checking it.
apx routing check routes.star
apx routing preview claude --rules routes.star --project . --model opus
apx routing explain claude --rules routes.star --mode print --account work --exhausted
apx routing explain codex --rules routes.star --mode exec --json
apx routing apply routes.star --if-current original.star
```

* `show` prints your saved policy. `default` prints the [starter policy](../internal/routing/default.star).
  Use `-` for standard input, as in `apx routing show | apx routing check -`.
* `check` compiles the file and checks the three function signatures. Use `preview` to exercise a
  particular path and catch runtime mistakes such as misspelled field names or missing measurements.
* `explain` adds executed conditions and returns with line numbers, up to 100 entries. Use `--json`
  for a machine-readable decision and trace. An explicit login skips `start`.
* Both commands use the active policy unless you pass `--rules FILE`. They read local data without
  sending model requests, editing the policy or changing balances.
* `apply` validates and saves. The optional `--if-current ORIGINAL` rejects stale edits. Open sessions
  use the new policy on the next request. A session's login stays fixed.

Use `--project DIR` to include checkout history, or `--project-name "Client App"` for an exact **Usage**
label without that history. The default is the current directory. Use `--mode interactive` (default),
`--mode print` (also `--print`) or `--mode sdk` for Claude, and `--mode interactive` or `--mode exec`
for Codex. Claude also supports `--fast`. `--exhausted` simulates a blocking limit **after** subscription
selection. Use `--account` to pin the subscription under test.

Test a monthly reserve on either side of its cutoff with a draft from the [examples](routing-examples.md).

```powershell
apx routing explain claude --rules routes.star --project-name "Side project" --exhausted --budget-left main=24.99
apx routing explain claude --rules routes.star --project-name "Side project" --exhausted --budget-left main=25
```

Repeat `--budget-left ID=USD` for other budgets. Use IDs or unambiguous names from `apx limit`.
Amounts must fit within the configured monthly limit and represent the balance before any credit reserve.
Simulated balances cannot reactivate disabled keys or renew grants. JSON includes `assumed_budget_left`.

### How decisions work

All three functions take one argument. They return objects supplied by the proxy. Strings, invented keys
and subscriptions from another provider cannot authorize a payment.

1. **`start(ctx)`** returns one of `ctx.subscriptions` (signed-in subscriptions for this tool) or `None`
   to decline the launch. `ctx.subscription_last_here` is the last subscription used in the checkout
   if available, otherwise `None`. The starter favors measured included usage away from a limit,
   then remaining included usage, unknown readings, usable paid extras, then any available login.
   Within a group it prefers the last subscription here, then the largest measured allowance.
2. **`offer_on_exit(ctx)`** chooses from `ctx.alternative_subscriptions` or returns `None`. Alternatives
   have confirmed included usage for this model. The proxy checks the chosen login and retries without it
   if it has signed out. The starter requires `ctx.subscription.exhausted` and avoids alternatives near
   their limits. A policy can also offer a switch earlier. The proxy evaluates this choice before
   `live` so it can affect spending. Only an interactive exit can prompt to move the conversation,
   and moving it requires confirmation. A one-shot command can suggest a rerun with `--account`.
3. **`live(ctx)`** returns a list of eligible payments in preference order, including on the first request.
   `ctx.subscription` is the fixed session login. `ctx.exit_subscription` is the offer above or `None`.
   Return `[]` to stop. Duplicate entries count once. Retries drop failed candidates and reevaluate the
   policy before an answer starts. No stops or failures silently enable other sources.

The proxy skips exit offers for Claude fast mode and free Codex automatic reviews. A free review can
only use the ChatGPT login. It cannot change the conversation's exit offer.

### Fields and units

Every function can read `ctx.tool` (`"claude"` or `"codex"`), `ctx.provider` (`"anthropic"` or
`"openai"`), `ctx.mode`, `ctx.project`, `ctx.model` and `ctx.fast`. Project and model are empty strings
when unknown. Project names match **Usage** exactly. Separate checkouts can share a label and have
different login histories. Use stable subscription and budget IDs from `apx accounts` and `apx limit`.

| Subscription field | Meaning |
| --- | --- |
| `s.id`, `s.name` | Stable account ID and display name. |
| `s.remaining`, `s.used` | Percent left and used on the tightest applicable limit, from 0 to 100, or `None` without a reading. |
| `s.unknown`, `s.exhausted` | Missing readings and a confirmed blocking limit, respectively. |
| `s.near_limit` | Paid extras can pay and usage has reached 98% of a five-hour limit or 99% of a longer limit. |
| `s.eligible(source)` | Provider and request eligibility for `"included_subscription_usage"`, `"api_credit"`, `"api_budget"` or `"usage_credits"`. API checks consider available keys for the tool. The included subscription allowance requires a confirmed reading for this check. |
| `s.runway_hours`, `s.active_sessions` | Estimated hours left and recent session count for the applicable weekly limits. |

In `live`, concatenate or filter these lists. Each entry has a `source` matching the strings above.

| Payment list | What it contains |
| --- | --- |
| `ctx.included_subscription_usage` | Usage covered by the current subscription at no additional charge. The proxy can try this login even without a reading. |
| `ctx.api_credits` | Eligible monthly credit keys for Claude print and SDK calls. |
| `ctx.api_budgets` | Ordinary API keys with room in their budgets, in configured key order. |
| `ctx.usage_credits` | Paid extras on the same subscription when enabled and usable after a limit or for fast mode. |

API entries have `id` (budget ID), `key_id`, `usd_left` (spendable dollars after any credit reserve),
`remaining` (spendable percentage), `active_sessions` and `runway_hours`. Unlimited budgets have
`None` for both balance fields. `ctx.budget("main")` returns the first eligible ordinary key on that
budget or `None`. Filter the full list to keep multiple keys on the same budget.

Use `budget_id("Work")` to resolve a display name to the configured budget ID. It ignores case
and surrounding whitespace and searches all configured budgets, including exhausted budgets and
those without keys. A name must match exactly one display name. The lookup grants no payment
access. Provider, balance and key checks still determine which payments appear in `live`.

Put `WORK = budget_id("Work")` above the functions to resolve it once at load time. Then use
`ctx.budget(WORK)` for the first eligible key or `[b for b in ctx.api_budgets if b.id == WORK]`
for all of them. A missing or ambiguous top-level reference fails `check` and prevents saving the
policy or a conflicting budget edit. Before renaming a referenced budget, replace the lookup with
its stable ID, rename the budget, then update the policy to use the new name.

Session counts cover the last 30 minutes. Forecasts use chart rates at the current load, without
intervening resets. Missing rates give `None` and an exhausted subscription has zero runway.
The proxy loads this data only on access and reuses rates and counts for 30 seconds. Eligibility
and balances are checked on each decision.

### Execution and upgrades

The proxy compiles the policy on load or save and shares frozen functions across requests.
Only **Explain** instruments the source. The embedded interpreter has no file, network, import
or process APIs. It accepts up to 32 KiB of UTF-8 and limits evaluation to 50,000 interpreter steps.
It runs in the proxy process without a separate memory quota. Install policies you trust.
Runtime errors stop routing with a diagnostic.

To upgrade a version 3 configuration, export the old policy with `apx routing show`, port it to
Starlark and pass `-RoutingPolicy .\routes.star` to the installer. It checks the file before stopping
the proxy. With the new binary and a stopped proxy, `apx routing apply routes.star` can also install
the replacement directly. Earlier configuration versions must first be upgraded to version 3.
The proxy never substitutes a new spending policy for an existing one automatically.

## Accounts

The install script finds the Claude and Codex logins in your home folder (`~/.claude`, `~/.claude-work`, `~/.codex`, ...).

```powershell
apx accounts                       # list names, IDs and aliases
apx claude --account claude       # only this session
apx accounts detect                # after signing in to another account
apx accounts add --tool claude --id work --name "Work Claude" --dir D:\claude-work   # a login in any other folder
apx accounts rename claude-work "Work Claude" --aliases work,office
```

The local proxy passes on the login that Claude Code or Codex sent with the request, only to the provider it belongs to. It
reads login files to ask how much usage is left. It never copies, stores or renews a login.

## The same settings on every account

Claude Code and Codex keep settings per account, and a conversation that moves gets the settings of the account it moves to. So it
could suddenly stop asking for permission, or miss a skill. When your accounts differ, the **Subscriptions** tab says so. **Sync settings**
there shows what would change and copies one account's settings to all the others, or to the ones you choose.

| | Claude Code | Codex |
| --- | --- | --- |
| Made the same | `settings.json` | `config.toml` |
| Added or replaced | `CLAUDE.md`, `keybindings.json`, agents, commands, output styles, rules, skills | `AGENTS.md`, prompts, rules, skills |
| Stays as it is | the login and settings about signing in, conversations, memory | the same |
| To do yourself | MCP servers added with `claude mcp add`, installing plugins. The dashboard lists what is missing | |

* What gets replaced is saved in a `settings-backup` folder in that account's folder first.
* Skills, agents and the like that only the other account has stay there.
* It copies once, when you press the button. Later changes aren't copied by themselves.

## API keys and budgets

A **budget** is an amount per calendar month. It covers one key, or several keys that share it. Key order breaks ties within a source. A
budget without an amount has no limit.

On the **API Keys** tab you can add, test, rename, replace, reorder, turn off or delete keys, and add or change
budgets. Everything is stored in `secrets/keys.json` (ignored by git, only readable by you). You can edit that file too:
changes apply within a second, and a file with a mistake is ignored until it is fixed.

```powershell
apx keys list                   # your keys, in the order they are used, and their budgets
apx keys test                   # ask each provider whether the key works
apx keys import some.env        # picks up ANTHROPIC_API_KEY / OPENAI_API_KEY
apx limit                       # what this month has cost so far, per budget
apx limit set 500               # the first budget: at most $500 per calendar month
apx limit set 200 "Side project"
apx limit off "Side project"    # no limit
```

* A change applies to the very next request.
* The request that crosses the line is allowed to finish, because its cost isn't known until it ends. So a budget can be exceeded
  by at most one request per open session.
* A model without a price yet counts at the price of the model with the most similar name. An answer that was cut off
  counts with an estimate of its tokens.
* Listing models and counting tokens is free and keeps working.
* **Spending follows the actual secret**, not the key's name. A new key, or a key whose secret you replace, gets its own line
  ("main …a1B2" and "main …x9Qk"), and renaming a key keeps its history together. Replaced and deleted keys stay in `keys.json`
  as names and dates, without the secret. What they spent this month still counts against their budget.
* If you move a key to another budget, what it spent this month moves along.
* If your project's own code calls Anthropic with its own key through an inherited `ANTHROPIC_BASE_URL`, it still bills
  *that* key. Those requests are never counted against a budget or blocked.

## A subscription's monthly API credit

Claude Max, Ultra and Team plans [come with API credit](https://support.claude.com/en/articles/17154008) that is granted when
the plan renews and expires a month later. On the **API Keys** tab, choose **monthly credit** and enter the amount granted, what
the Console says is left, when it expires, and the subscription it comes with.

* It follows the grant's own dates instead of the calendar month.
* **It only pays for `claude -p` and the Agent SDK.** Anthropic doesn't let the credit cover interactive Claude Code: that would be
  billed to the balance you bought. Interactive sessions skip the key and go on to the next way to pay.
* When the next month begins, it waits six hours for the new credit to arrive. If the plan isn't the same any more, it stops and asks
  you to check, because without a new credit the key would spend your own money.
* It stops 1% before the end, for the same reason.
* Only requests that go through the local proxy are counted. If other programs use the credit as well, enter what is left again now
  and then: Anthropic has no way for programs to ask.

## What is counted

* **Overview tab and widget:** a subscription's limits cover all use of it, also from the apps and other computers.
* **Usage tab:** Claude Code and Codex sessions on this computer. The providers only tell how much of a limit is used right now, so
  the time before the local proxy first asked is estimated from your sessions.
* **Requests tab:** every request that went through the local proxy.
* **In the terminal:** each command says what will pay when it starts, and what the session used when it ends.
* **Prometheus:** `GET /metrics` has requests, tokens and cost by provider, key, model and program, and `cap_month_spend_usd` and
  `cap_month_limit_usd` for each budget.

**Codex can show 0% after a request.** The weekly percentage comes from ChatGPT. When it reports zero, the dashboard and
widget also show how many requests this PC recorded for that subscription since the weekly reset, if any. The reset can
fall in the middle of the calendar week shown in the Usage table.

**Plain `claude` and `codex` sessions** are counted too. The local proxy reads them from the conversation logs these programs keep on
this computer, once a minute. It takes the time, model, token counts, folder and ids of each answer, and nothing of what was
written. They show up as "Subscription, other sessions", because the logs don't say whether included usage or usage credits
paid. They never count against a budget. Not included: the Claude and ChatGPT apps, other computers, and
conversations that Codex has already compressed (`.jsonl.zst`).

Costs are computed from the token counts each response reports (input, cache reads, 5-minute and 1-hour cache writes, output
including reasoning, web searches), including long-context prices, OpenAI service tiers, and Anthropic's fast mode and US-only prices.
Every row keeps the provider's own usage numbers, so history can be priced again (`apx pricing reprice --all`).

The usage chart groups nested worktrees by the enclosing checkout when session or Git metadata identifies it.
Separate top-level folders stay separate. When the checkout is unknown, the recorded project name stays in place.
The history scanner looks back 731 days for local logs so the previous calendar year can be included.

Weekly forecasts weight the latest 1, 2 and 4 hours of provider readings at 60%, 30% and 10%. API budgets use
the latest two hours of spend. A budget with no recent spend can show a longer average of up to seven days.
Each rate already includes concurrent sessions. Hover or focus a run-out estimate for its local date and time.
The estimates assume the same load continues through the reset.

To compare rates on your own data, run `python scripts/backtest_pace.py` from the checkout. This optional
read-only check scores overlapping 1, 2 and 4 hour forecasts with at least one recently active session.
The continuous subset also has activity throughout the forecast. Lower errors mean closer estimates of usage.
API comparisons use individual keys with at least $1 of spend in a month, since keys can move between budgets.

## Commands

`apx` lists the available commands. Use `apx claude` or `apx codex` followed by the usual Claude Code or Codex
arguments. The installer also provides `claude-auto` and `codex-auto` as aliases for these two commands.
Both forms accept `--account NAME` to select the starting login for a session.

```powershell
apx claude --account work --resume
apx codex exec "Summarize this repository"
apx ui                          # open the dashboard
apx usage --period month        # choose day, week, month, quarter or year
apx usage --all --by project    # with subscriptions, by project. Also: model, key, client, billing
apx summary --json              # this month's spend on API keys, by program
apx status                      # is the local proxy running, and where is everything
apx start | stop | restart
```

`apx usage` shows your API keys only, unless you add `--all`. Show one key with `--key <id|label>`, more periods with `--n`, and
data for scripts with `--json`.

## Settings

Set these as environment variables, then run `apx restart`.

| Variable | Default | What it does |
| --- | --- | --- |
| `CAP_FISCAL_START_MONTH` | `1` | The month your fiscal year starts in. With `2`, Q1 is February to April |
| `CAP_TZ` | your system's | Time zone for days, weeks and months, such as `America/New_York` |
| `CAP_ADDR` | `127.0.0.1:8484` | Address of the local proxy |
| `CAP_HISTORY` | `1` | `0` stops reading the logs of plain `claude` and `codex` |
| `CAP_QUIET` | `0` | `1` hides the lines that `apx claude` and `apx codex` print |
| `CAP_PRICING_AUTO` | `1` | `0` turns off the daily price update |
| `CAP_PRICING_INTERVAL` | `24h` | How often to look for new prices |
| `CAP_PRICING_MIN_AGE` | `72h` | How long a price list must have been public before it is used |
| `CAP_HOME` | the repo's folder | Where `secrets` and `data` are kept |

## Prices

Prices come from LiteLLM's `model_prices_and_context_window.json`: **only that file**, never the LiteLLM package or its code. It is
only read as data, with checks that reject absurd or negative prices.

* **Built in:** `internal/pricing/data/litellm.json`, a filtered copy from one exact release commit, with the original's SHA-256.
* **Daily updates:** the local proxy looks for the newest stable release that has been public for at least **3 days**, because a
  tampered release is usually pulled within hours. It downloads the file at that release's exact commit, checks it and saves it
  to `data/pricing/litellm.json`. It never goes back to an older release by itself.
* **Held for review:** if any model's price would change more than **2×**, or more than 10% of the models would disappear, the
  update waits. The dashboard says so, and `apx pricing accept` installs it.
* Only requests that had no price yet are priced again. The rest keep the price of their time.
* **Your own prices:** put them in `data/pricing-overrides.json`. Models newer than any release go in
  `internal/pricing/data/overrides.json`, with a source.

```powershell
apx pricing info                       # active list, last and next check, anything held
apx pricing check | accept | rollback
apx pricing update --tag v1.111.0      # for development: change the built-in list
```

## How sessions are connected

* **One Go program** (`bin/apx.exe`) is installed under several names. It acts on its own name.
* **Your settings are used, and only changed if you press Sync settings.** Claude Code gets its address through the environment. Codex keeps its built-in `openai`
  provider and only its address changes (`-c openai_base_url=...`), which is what keeps `codex resume` working.
* **API keys are added by the local proxy.** Claude Code, Codex and the commands they run get a local access token instead.
* **The widget** (`widget/`, C#) only draws what the local proxy says at `/api/status`.

## Known issues

* **Remote Control doesn't work in these sessions.** Claude Code turns it off whenever requests go through a proxy.
* After Codex *compacts* a conversation, only the account or OpenAI organization that wrote the summary can read it. If that happened
  on your subscription and it then runs out, an API key can't continue that conversation. The session says so. The same goes for
  two OpenAI keys from different organizations.
* Codex shows "Running without the shared background server… requires embedded mode" because of the `-c` option. That is expected.
* With a ChatGPT login, [OpenAI makes automatic safety reviews free](https://help.openai.com/en/articles/11369540-using-codex-with-your-chatgpt-plan).
  The dashboard keeps `codex-auto-review` requests and tokens visible, assigns them $0 cost and value, and excludes
  them from subscription limits. API key requests still use API pricing.
* Claude's thinking blocks belong to the account that made them. After a switch between subscription and API key, the API drops older
  ones without billing them. The conversation's text carries over.

## Running it on a server

`Dockerfile` builds a small image for paying with API keys from other computers. `apx claude` and `apx codex` don't work with
it, only plain Claude Code pointed at it. On an address other than this computer, it needs `CAP_ALLOW_REMOTE=1`, only
uses your API keys, and asks for a login on the dashboard (`/login?token=<admin token>`). Put TLS in front of it.

```powershell
$env:ANTHROPIC_BASE_URL = "https://apx.example.com/anthropic"
$env:ANTHROPIC_AUTH_TOKEN = "<client token from secrets/keys.json>"
claude
```

## Removing it

```powershell
bin\AIUsageWidget.exe --uninstall   # its shortcuts
bin\AIUsageWidget.exe --exit
bin\apx.exe stop
```

Then delete the folder and take its `bin` folder off your user PATH. Your Claude Code and Codex settings, logins and conversations
were never moved, so nothing else needs undoing.

## Tests

```powershell
go test ./...                                         # everything in Go, against fake providers
tests\e2e\.venv\Scripts\python tests\e2e\run_auto.py  # the real programs, fake providers. Free, about 40 seconds
tests\e2e\.venv\Scripts\python tests\e2e\run_e2e.py   # with your real subscriptions, incl. both interactive screens
```

Setup for the last two:

```powershell
uv venv tests\e2e\.venv --python 3.10
uv pip install --python tests\e2e\.venv\Scripts\python.exe -r tests\e2e\requirements.txt
```

`run_e2e.py` drives both programs' own screens through a real Windows terminal, resumes conversations from plain `claude` and
`codex` and back, and checks that your normal settings and logins are untouched. It uses cheap models and a little of your
subscriptions' included usage.
