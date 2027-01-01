def start(ctx):
    available = [
        s for s in ctx.subscriptions
        if s.eligible("included_subscription_usage")
    ]
    safe = [s for s in available if not s.near_limit]
    unknown = [s for s in ctx.subscriptions if s.unknown]
    paid = [s for s in ctx.subscriptions if s.eligible("usage_credits")]

    choices = safe or available or unknown or paid or ctx.subscriptions
    if ctx.subscription_last_here in choices:
        return ctx.subscription_last_here
    if available:
        return max(choices, key = lambda s: s.remaining)
    return choices[0] if choices else None


def live(ctx):
    api = ctx.api_credits + ctx.api_budgets
    if ctx.subscription.near_limit:
        order = api + ctx.included_subscription_usage
    else:
        order = ctx.included_subscription_usage + api

    if not ctx.exit_subscription:
        order += ctx.usage_credits
    return order


def offer_on_exit(ctx):
    if not ctx.subscription.exhausted:
        return None

    safe = [s for s in ctx.alternative_subscriptions if not s.near_limit]
    return max(safe, key = lambda s: s.remaining) if safe else None
