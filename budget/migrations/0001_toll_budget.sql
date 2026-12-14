-- toll/budget: spending counters and holds.
CREATE TABLE IF NOT EXISTS toll_budget_counters (
	subject TEXT NOT NULL,
	period TEXT NOT NULL,
	bucket TIMESTAMPTZ NOT NULL,
	spent BIGINT NOT NULL DEFAULT 0,
	reserved BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (subject, period, bucket)
);

CREATE INDEX IF NOT EXISTS toll_budget_counters_period ON toll_budget_counters (period, bucket);

CREATE TABLE IF NOT EXISTS toll_budget_holds (
	request_id TEXT PRIMARY KEY,
	state TEXT NOT NULL,
	estimate BIGINT NOT NULL,
	reserve JSONB NOT NULL,
	charge JSONB NOT NULL,
	created_at TIMESTAMPTZ NOT NULL,
	expires_at TIMESTAMPTZ NOT NULL,
	finished_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS toll_budget_holds_open ON toll_budget_holds (expires_at) WHERE state = 'open';

CREATE INDEX IF NOT EXISTS toll_budget_holds_ended ON toll_budget_holds (finished_at) WHERE state <> 'open';
