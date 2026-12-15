-- Remote URLs the user split apart ("not the same project"). Stored in both
-- orders; automatic merging never joins repos holding a separated pair.
CREATE TABLE repo_separations (
    a TEXT NOT NULL,
    b TEXT NOT NULL,
    PRIMARY KEY (a, b)
);
