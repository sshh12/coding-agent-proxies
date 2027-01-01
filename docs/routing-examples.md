# Starlark routing examples

Each example is a complete policy. Replace the project names and IDs with your own before saving.
Use **Overview → Routing policy → Explain** or save a script as `draft.star` and test it from a checkout.

```powershell
apx routing check draft.star
apx routing explain claude --rules draft.star
apx routing preview claude --rules draft.star --mode print --exhausted
apx routing explain codex --rules draft.star --mode exec --exhausted
```

The [policy reference](details.md#routing-rules) lists the fields. These examples intentionally
choose different fallback orders. To keep your current preferences, edit only the relevant
function in a copy of `apx routing show`.

## Use monthly credit before included usage

For eligible Claude print and SDK requests, spend the grant first. Swap the return line for
`return ctx.api_credits + ctx.api_budgets + ctx.included_subscription_usage` to prefer **all** API funding on either
provider. Interactive Claude and Codex have an empty `ctx.api_credits` list.

```python
def start(ctx):
    return ctx.subscription_last_here or (ctx.subscriptions[0] if ctx.subscriptions else None)

def live(ctx):
    return ctx.api_credits + ctx.included_subscription_usage + ctx.api_budgets

def offer_on_exit(ctx):
    return None
```

## Choose a subscription and a budget by project

Use a different account for the same project on each tool. Projects outside the map keep their
last login when available. A missing required login stops automatic launch. An explicit
`--account` still overrides it. The live policy permits only the designated budget for a mapped
project and only included usage elsewhere.

```python
PROJECTS = {
    "Client App": {"claude": "work", "codex": "team", "budget": "company"},
    "Side project": {"claude": "home", "codex": "personal", "budget": "personal"},
}

def start(ctx):
    project = PROJECTS.get(ctx.project)
    if project:
        for s in ctx.subscriptions:
            if s.id == project[ctx.tool]:
                return s
        return None
    return ctx.subscription_last_here or (ctx.subscriptions[0] if ctx.subscriptions else None)

def live(ctx):
    project = PROJECTS.get(ctx.project)
    if not project:
        return ctx.included_subscription_usage
    return ctx.included_subscription_usage + [b for b in ctx.api_budgets if b.id == project["budget"]]

def offer_on_exit(ctx):
    return None
```

## Switch to an API budget at 95% usage

Prefer the company budget for one project once the tightest applicable limit reaches 95%.
Keep included usage as a fallback if the budget runs out. With no reading, try the subscription first.

```python
def start(ctx):
    available = [
        s for s in ctx.subscriptions
        if s.eligible("included_subscription_usage")
    ]
    if available:
        return max(available, key = lambda s: s.remaining)
    return ctx.subscriptions[0] if ctx.subscriptions else None

def live(ctx):
    company = [b for b in ctx.api_budgets if b.id == "company"]
    if ctx.project == "Client App" and (ctx.subscription.used or 0) >= 95:
        return company + ctx.included_subscription_usage
    return ctx.included_subscription_usage + company

def offer_on_exit(ctx):
    return None
```

## Reserve part of a shared budget

Replace `"Main"` with the display name of the shared budget from `apx limit`. For Side project and
unknown projects, allow the shared budget at exactly $25 and skip it below that amount. All other eligible keys keep their relative order. A missing balance fails the reserve check.
The threshold is checked before a request, so one response can take the balance below $25.

```python
SHARED = budget_id("Main")
RESERVE_USD = 25

def start(ctx):
    return ctx.subscription_last_here or (ctx.subscriptions[0] if ctx.subscriptions else None)

def live(ctx):
    budgets = ctx.api_budgets
    if ctx.project in ("Side project", ""):
        budgets = [b for b in budgets if b.id != SHARED or (b.usd_left or 0) >= RESERVE_USD]
    return ctx.included_subscription_usage + ctx.api_credits + budgets

def offer_on_exit(ctx):
    return None
```

## Spread parallel projects across subscriptions

Choose the subscription with the fewest recent sessions, then the most usage left. Prefer API
funding below 30 minutes of estimated runway. The session count is a rolling measurement,
so two simultaneous launches can still choose the same subscription.

```python
def by_load(s):
    return (s.active_sessions, -s.remaining)

def start(ctx):
    available = [
        s for s in ctx.subscriptions
        if s.eligible("included_subscription_usage")
    ]
    if available:
        return min(available, key = by_load)
    return ctx.subscriptions[0] if ctx.subscriptions else None

def live(ctx):
    hours = ctx.subscription.runway_hours
    api = ctx.api_credits + ctx.api_budgets
    if hours != None and hours < 0.5:
        return api + ctx.included_subscription_usage
    return ctx.included_subscription_usage + api

def offer_on_exit(ctx):
    if ctx.subscription.exhausted and ctx.alternative_subscriptions:
        return min(ctx.alternative_subscriptions, key = by_load)
    return None
```

## Offer another subscription before paying for extra usage

Skip ordinary budgets. Allow paid extras only for Claude when no other subscription has
confirmed headroom. The offer prompts on interactive exit. No live request switches logins.
To opt out of paid extras entirely, return only `ctx.included_subscription_usage` from `live`.

```python
def start(ctx):
    available = [
        s for s in ctx.subscriptions
        if s.eligible("included_subscription_usage")
    ]
    choices = available or ctx.subscriptions
    if ctx.subscription_last_here in choices:
        return ctx.subscription_last_here
    return choices[0] if choices else None

def live(ctx):
    if ctx.provider == "anthropic" and not ctx.exit_subscription:
        return ctx.included_subscription_usage + ctx.usage_credits
    return ctx.included_subscription_usage

def offer_on_exit(ctx):
    if ctx.subscription.exhausted and ctx.alternative_subscriptions:
        return max(ctx.alternative_subscriptions, key = lambda s: s.remaining)
    return None
```
