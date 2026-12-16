-- Which owners' repos a forge account tracks. Listing an account returns
-- every repo of every org the user belongs to (on GitHub, all of Epic Games
-- for anyone with Unreal Engine access), so only the account's own repos are
-- tracked by default; other owners are opted in here. A repo some device has
-- checked out is tracked whatever its owner.
CREATE TABLE forge_account_owners (
    account_id INTEGER NOT NULL REFERENCES forge_accounts(id) ON DELETE CASCADE,
    owner      TEXT NOT NULL,          -- lowercase; "group/subgroup" on GitLab
    include    INTEGER NOT NULL DEFAULT 0,
    repos      INTEGER NOT NULL DEFAULT 0, -- how many the forge listed, at last sync
    PRIMARY KEY (account_id, owner)
);
