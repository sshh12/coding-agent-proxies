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

**Live sessions keep their login.** If another plan has room and API funding runs out, the starter rules
stop before spending usage credits. After an interactive session exits, press **s** to reopen the conversation
on the offered account. The launcher can also offer that handoff while API funding remains available.
A one-shot command shows how to rerun with `--account` if another plan has room and no source can pay.
If the local proxy dies, an open session starts it again within seconds.

When resuming by conversation ID, the launcher uses the login with the most recently updated local copy.
For an unnamed resume such as `--continue` or `resume --last`, it uses the latest known login for the project
when available and lets the CLI choose from its history. A resume copies a transcript between login folders
only when you explicitly select an account or confirm a handoff.

## Routing rules

Open **Overview → Routing rules** to edit, preview and save. The CLI works with the same rules.
Preview checks local state without sending a model request or saving a draft.

```powershell
apx routing show | Set-Content -Encoding utf8 original.txt
Copy-Item original.txt routes.txt
# Edit routes.txt.
apx routing check routes.txt
apx routing preview claude --rules routes.txt --project . --model opus
apx routing preview claude --rules routes.txt --print
apx routing preview claude --account work --exhausted
apx routing preview codex --rules routes.txt --account work --json
apx routing apply routes.txt --if-current original.txt
```

Use `-` for standard input wherever a file is accepted. For example, `apx routing show | apx routing check -`
validates the saved program. `--fast` models Claude fast mode. By default, preview uses the current folder.
Use `--project DIR` for a checkout and its login history, or `--project-name "Client App"` to match a
Usage label without looking up history. A blank project in the dashboard previews a new project.
`apx routing apply routes.txt` validates and saves. Add `--if-current original.txt` to reject the save
if the active rules have changed since you exported them. Changes apply on the next request.

Use **Simulate plan limit** or `--exhausted` to see what happens when the selected login reaches its limit.
The simulation uses current readings for all other inputs. For a budget that resets at midnight, the
first request after midnight checks the new balance automatically.

### Test a budget cutoff

Run `apx limit` to find budget IDs in brackets. `apx limit --json` returns each budget's ID, name, limit,
balance and reset time. For example, to keep the last $25 of budget `main` for other projects, replace
the bare `api_budget` line under `live` with these three rules.

```text
  api_budget unless project = "Side project"
  api_budget if budget = main and usd_left >= 25
  api_budget unless budget = main
```

With this draft, the project can still use `main` at $25. It skips that budget at $24.99. Other named
projects can use it at either balance. The proxy checks completed spend, so requests already in flight
can take the balance below the cutoff.

```powershell
apx routing preview claude --rules routes.txt --project-name "Side project" --exhausted --budget-left main=24.99
apx routing preview claude --rules routes.txt --project-name "Side project" --exhausted --budget-left main=25
apx routing preview codex --rules routes.txt --project-name "Other" --exhausted --budget-left main=24.99 --json
```

`--budget-left ID=USD` accepts a budget ID or display name and a balance from zero to the monthly limit.
Repeat it for different budgets. Unlimited budgets have no balance to simulate. For credits, enter the
balance before the reserve. The proxy still checks the provider, key health, credit dates and request type.
The preview recalculates eligibility, percentage left and time remaining using the recent pace.
`--json` includes simulated amounts in `assumed_budget_left`. Previews leave actual balances and rules unchanged.

### Starter rules

The initial program is below. A migration preserves existing spending opt-outs by leaving out those live sources.

```text
start
  login by project, remaining if eligible(included) and not near_limit
  login by project, remaining if eligible(included)
  login by project if unknown
  login by project if eligible(usage_credits)
  login by project

live
  included unless near_limit
  api_credit if tool = claude
  api_budget
  included
  usage_credits unless handoff

handoff
  login by remaining if exhausted and not near_limit
```

* **start** selects a login for the requested tool. `project` prefers the last successful login in the checkout,
  including API-funded requests and native CLI history with a known project folder. Nested worktrees follow the
  checkout. Separate checkout paths stay separate. The first rule ranks logins with enough room to avoid the overage thresholds.
  The second allows logins near those thresholds if no safer measured plan is available. Within each tier,
  `project` wins first, then `remaining` ranks the others.
  A known allowance outranks a login without readings. If every plan is spent, choose a login with usable
  extra credits as a last resort for later, then any login. The live rules still decide what pays.
  `--account` skips this section. Management commands such as logout use the CLI's normal environment
  unless an account is specified.
* **live** orders payment sources for the session's login and provider. Keys within a class keep their order
  unless ranked explicitly. A failed key is skipped on retries. The second `included` line lets a nearly full
  plan cover a request when API funding is unavailable. Each candidate is tried at most once for fallback.
  Remove a source from this section to exclude it. If no source matches, the proxy stops. Included usage
  and paid overage use the same provider login. A provider can bill a request that crosses its limit before
  reporting it, so disable paid usage at the provider if you need a hard block. Free Codex auto-reviews
  can use only the ChatGPT login, even after the plan runs out. A review cannot change the exit offer.
* **handoff** ranks other logins with confirmed headroom for the same tool and model. It can only offer a move
  after exit. The starter rule excludes logins at risk of overage with `not near_limit`.
  The `handoff` test means an alternative qualifies, even for a one-shot command where
  users must rerun manually. Use `off` as the only line to disable this check. That also makes
  `usage_credits unless handoff` allow paid extras whenever eligible. Remove the line to exclude them.

Write one line per rule, with all three sections present. Whitespace separates words. `#` starts a comment.
The first matching line for each candidate wins. `by` ranks from highest to lowest, left to right.
Use `if` with tests joined by `and`. Negate individual tests with `not`, as in
`usage_credits if tool = claude and not handoff`. The shorthand `unless` accepts one test.
Another line can express an alternative. Use `<`, `<=`, `=`, `>=` or `>` for numbers.
Missing measurements sort last and fail comparisons, including negated comparisons.

| Test or field | Meaning |
| --- | --- |
| `tool = claude`, `tool = codex` | Scope a rule to the tool and its provider. |
| `project = "client app"` | Exact project name from **Usage → Group chart & table by → Project**, available in all three sections. Double quotes allow spaces and `#`. |
| `account = work`, `budget = main`, `key = primary`, `model = gpt-6` | Match an exact account ID, API budget ID, key ID or model. Launch knows only a model supplied on the command line. |
| `eligible(included)` | This login has measured room for this model. Claude fast mode has no included allowance. |
| `eligible(api_credit)` | A healthy key on a qualifying monthly grant can pay this request. Claude interactive sessions and Codex cannot use Claude grants. |
| `eligible(api_budget)` | A healthy key for this provider has a usable ordinary budget. An unlimited budget qualifies. |
| `eligible(usage_credits)` | The provider reports enabled, funded extras and included usage cannot cover this request. |
| `unknown`, `near_limit` | No applicable reading, or a risk of overage at the thresholds above. |
| `exhausted` | The pinned plan has a blocking limit for this model. |
| `remaining >= 10%`, `usd_left > 5` | Smallest percentage left across applicable windows, or percentage and spendable dollars on an API budget. Monthly credit excludes its reserve. Unlimited budgets have no numeric balance. |
| `runway > 90m` | Time until depletion at the recent pace, using measured weekly limits or API spend. The estimate assumes no intervening reset. A spent plan has zero time left. Otherwise a missing rate gives an unknown estimate. |
| `plan_remaining`, `plan_runway` | The active plan's values while considering a live payment or a handoff. Use these on `usage_credits` to check the plan. Extras have no separate measured percentage or forecast. |

The project name comes from the checkout root, or the working folder outside a checkout. Two checkouts
that appear under the same name in Usage match the same `project = ...` condition. The `by project`
ranking uses each checkout's own history. Preview shows the resolved project name.
A missing project fails both positive and negated project tests.

Eligibility always checks the provider before applying preferences. A rule can exclude a source or prioritize
another based on eligibility. A failed login or key drops out of eligibility for the rest of that request.
Rules cannot enable a disabled key, reopen a spent budget, or change the live login.
For example, place `api_budget by usd_left if tool = codex and runway >= 2h` before `api_budget` to prioritize
longer-lasting Codex budgets. Add `login by remaining if plan_runway < 30m` in `handoff` to offer a move early.

### Routing by project and remaining allowance

For example, `login if project = "client app" and account = work` in `start` prioritizes a particular
subscription. Put `api_budget if project = "client app" and budget = team and plan_remaining <= 5%`
above `included` in `live` to use that budget from 95% usage on the tightest applicable plan limit.
The next request uses the latest reported reading. A single request can cross the threshold. If the
budget is blocked, the proxy continues down the rules. Keep an appropriate fallback for missing readings
and unexpected provider refusals. A bare `api_budget` can admit other budgets on that project.

See [six complete policies and the limits of each](routing-examples.md). Direct requests made with
the proxy's client token have their own key order. These rules govern auto sessions.

### Choosing API funding first

The `start` section picks the login that owns the session. The `live` section determines who pays,
including on the very first request. To try a monthly grant first, use included usage next, and reserve
ordinary API budgets for later, replace the `live` section with this one.

```text
live
  api_credit if tool = claude
  included
  api_budget
  usage_credits unless handoff
```

For **all API funding before subscriptions**, move `api_budget` above `included`. Claude interactive
sessions and Codex skip the grant automatically. If the grant runs out or a key is rejected, the next
eligible source can pay before an answer starts. The login stays fixed, including with `--account`.
To limit a preference to a particular budget and tool, use a line such as
`api_budget if tool = codex and budget = main and usd_left > 5` above `included`.
A later `api_budget` line can still match other keys.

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
  them from plan limits. API key requests still use API pricing.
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
