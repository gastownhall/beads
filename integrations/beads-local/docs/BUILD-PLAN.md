# Rolling five-build plan

`$BL_DATA/build-plan.txt` (or `$BL_PLAN`) holds the next five builds and a future pool. See `examples/build-plan.txt`.

Every sync-loop round runs `scripts/roll-plan.py`:

1. **Last build.** N is the highest published build in `$BL_PUBLISHED_FILE`, matched by `$BL_PUBLISHED_RE` (default `PUBLISHED build (\d+)`). If build N+1 is already being cut (a folder `N+1` in `$BL_CUTS_DIR`), N+1 counts as taken.
2. **A published build hands on its rest.** Its unfinished actions move to the front of the next planned build.
3. **Finished actions leave the plan.** An action is finished when its register status starts with Done or Dropped.
4. **Five builds ahead.** Builds N+1 to N+5 always exist. A missing build is created and takes the first `ROLL_TAKE` actions (default 8) of the future pool.
5. **The register follows.** Each planned action's target column in the register becomes `build B (plan)`. Pool actions get `future (plan)`.

**When a build is published,** the roll writes `$BL_DATA/.replan-due`, and `wait-ended.sh` wakes the lead. The lead re-organises and re-prioritises the five builds and the pool (by hand in build-plan.txt; foundations first), then deletes `.replan-due`. The script does the mechanical part and the lead does the judgement.

The plan file can be edited by hand at any time; the next round writes the register to match it.
