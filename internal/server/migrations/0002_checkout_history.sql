-- Index of the history samples each checkout last reported (proto.History).
-- Checkouts sharing samples are candidates for being one project; their
-- full summaries, in checkouts.state, decide.
CREATE TABLE checkout_history (
    checkout_id INTEGER NOT NULL REFERENCES checkouts(id) ON DELETE CASCADE,
    level       INTEGER NOT NULL,
    fp          TEXT NOT NULL,
    PRIMARY KEY (checkout_id, level, fp)
);
CREATE INDEX checkout_history_fp ON checkout_history(fp, level);
