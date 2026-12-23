# Loom — remaining work

## Knowledge store

- [ ] Cross-type linking — truths should link to related decisions and vice versa. Currently `related:` fields only reference siblings within the same type.
- [ ] Truth staleness — `verified_at` dates exist but nothing checks them. A truth verified 6+ months ago should be flagged for re-verification.
- [ ] Runbooks — the overview identifies runbooks as a separate durable asset type; the store has no place for them yet.
- [ ] Mental models — the most abstract asset type in the overview, also with no place in the store.
