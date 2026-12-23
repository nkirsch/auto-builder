-- Paid plan (TENANCY.md "Plan"): a monthly subscription per account with
-- included agent credit, prepaid top-ups, and the app directory.
ALTER TABLE billing_accounts
    -- '' not on the plan; else Stripe's subscription state as we track it
    ADD COLUMN plan_status TEXT NOT NULL DEFAULT ''
        CHECK (plan_status IN ('', 'active', 'past_due', 'canceled')),
    ADD COLUMN stripe_subscription TEXT NOT NULL DEFAULT '',
    ADD COLUMN plan_renews_at TIMESTAMPTZ,
    -- this period's included credit left; reset by each paid plan invoice
    ADD COLUMN included_micros BIGINT NOT NULL DEFAULT 0 CHECK (included_micros >= 0);

-- Every credit movement on a plan account, in millionths of a dollar.
-- The prepaid balance is sum(balance_micros); included_micros records what
-- a row took from (or, for a grant, set as) the period's included credit.
CREATE TABLE credits (
    id              BIGSERIAL PRIMARY KEY,
    account         INTEGER NOT NULL REFERENCES billing_accounts ON DELETE CASCADE,
    kind            TEXT NOT NULL CHECK (kind IN ('grant', 'topup', 'usage', 'adjust')),
    -- unique per movement, so webhook and tick retries apply once
    ref             TEXT NOT NULL UNIQUE,
    balance_micros  BIGINT NOT NULL DEFAULT 0,
    included_micros BIGINT NOT NULL DEFAULT 0,
    tenant          TEXT NOT NULL DEFAULT '',
    note            TEXT NOT NULL DEFAULT '',
    at              TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX credits_account ON credits (account, at DESC);

ALTER TABLE settings
    -- 0: no plan, and New app is for creators only
    ADD COLUMN plan_usd NUMERIC(10, 2) NOT NULL DEFAULT 0 CHECK (plan_usd >= 0),
    ADD COLUMN included_usd NUMERIC(10, 2) NOT NULL DEFAULT 3 CHECK (included_usd >= 0),
    -- a paid app provisions without waiting for a platform admin
    ADD COLUMN auto_approve BOOLEAN NOT NULL DEFAULT false;

ALTER TABLE tenants
    ADD COLUMN listed BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN blurb TEXT NOT NULL DEFAULT '';
