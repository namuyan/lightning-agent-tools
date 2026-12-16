# EXP-XXX: <title>
- status: planned | running | stopped | concluded
- hypothesis: <"Doing X changes Y by Z">
- basis: <why, with data references>
- target: <chan_id (treatment)>
- control: <comparison channel or pre-period>
- intervention: <exactly one variable, with value>
- primary metric: <e.g. fee income sat/day, local ratio slope>
- secondary metrics: <e.g. flow, failed HTLCs>
- period: <start> to <end> (minimum 14 days; first 24 h after a change are excluded)
- stop condition: <e.g. local ratio < 5% for 48 h, peer offline>
- confounders: <peer policy changes, mempool spikes, ...>
- result: <numbers>
- conclusion: supported | not_supported | inconclusive
- learning: <what goes into the playbook>

## Notes
