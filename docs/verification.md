# Verification

Some of grotz is a procedure of several parts, each of which can stop at any point: a deploy, a change of
keys. Tests try a few orders of events. These specifications are checked in every order, with
[tlala](https://github.com/tinkworks/tlala), which reads TLA+.

```bash
scripts/verify.sh                                  # every config, about a second
bin=$(scripts/verify.sh tlala)                     # the pinned tlala, for anything else
"$bin" check docs/verification/BlueGreen.tla --config docs/verification/BlueGreen.no-lease.cfg
```

The last one prints a counterexample, state by state. CI runs `scripts/verify.sh` in the job `lint`. It
downloads tlala's release once (version in `ci/tools.txt`, SHA-256 in `ci/tools.sha256`).

| Spec | What it is of | What it claims | State of the code |
| --- | --- | --- | --- |
| [`BlueGreen`](verification/BlueGreen.tla) | a deploy with two machines, its rerun, a rollback, the clean-up a day later | `OnlyTestedServe`, `SomebodyServes`, `FilesFollow`, `OneImage`, `RemovedSafely`, `Ends` | not written yet ([#95](https://github.com/tinkworks/grotz/issues/95)) |
| [`TenantKeys`](verification/TenantKeys.tla) | `tenant.sh`'s `add`, `rotate-key` and `remove` of pool tenants | `DeadStaysDead` | holds for one copy of the list (`TenantKeys.today.cfg`); the rest is for [#97](https://github.com/tinkworks/grotz/issues/97) |

## How it is laid out

`<Spec>.tla` has `<Spec>.cfg`, where all rules hold, and a `<Spec>.<name>.cfg` for each variant.
`models.tsv` lists every config with the result it must have. Most must fail: each leaves out one rule,
which shows that the rule is needed and that the spec would notice. A config that isn't in the list is an
error. The list has the form of `tlala check-all`, which 0.1.7 doesn't have yet.

A new or changed spec: keep it to seconds, leave out each important rule once, and say here what it
doesn't cover. Change the spec first when the procedure changes.

## BlueGreen

Every machine has one image for its whole life. A command has a goal, the machine that is to serve alone,
and decides each step from what Fly shows at that moment. So a deploy, its rerun, a rollback and the
daily clean-up are one procedure, and a kill between two steps loses nothing.

- `OnlyTestedServe`: no machine that failed its self-test, or never took it, is open or has a connection.
- `SomebodyServes`: one machine always takes new calls. One that sleeps counts, as a call wakes it. After a
  crash it still has to start.
- `FilesFollow`: when a build's next call goes to another machine, the files of all results it was given are
  in R2.
- `OneImage`: an executor only runs actions of the machine whose image it has.
- `RemovedSafely`: only a closed machine without calls is removed, and never the last proven one. Proven
  means that it served alone for a day.
- `Ends`: if somebody runs a killed command again, all ends with one tested machine serving, all executors
  on it, and nothing else left but stopped, proven machines.

The rules, and what happens without each (`BlueGreen.no-<rule>.cfg`):

| Rule | Without it |
| --- | --- |
| `closed`: green is created closed, in one call (`skip_service_registration`) | It gets calls before its test |
| `test`: it passes its self-test before it opens | A bad image serves |
| `hold`: both machines give a result only once its files are in R2, from before green opens until blue is stopped | Blue gives a result while both are open; the build's next call goes to green, which can't find the files |
| `flush`: green opens only once the files of blue's earlier results are in R2 | The same, with a result from before the deploy |
| `durable`: a machine told to hold still does after a restart | Blue sleeps or crashes, wakes without the rule, and the same happens |
| `overlap`: green opens before blue closes | For a moment nobody takes calls |
| `reopen`: a machine told to drain is told to take calls again before it opens | A rollback during the drain opens a blue that refuses every call |
| `limit`: a drain has a time limit | One call that never ends keeps the deploy from ending |
| `lease`: one command at a time, wherever it runs | A deploy closes blue while a rollback closes green |
| `byname`: an executor is given the machine's own private name | The app's name leads to both machines: a result of one compiler is stored as the other's |
| `proven`: the last proven machine stays until another is proven | Blue goes at once, and a rollback has nothing to go back to |
| `volumes`: a rerun also removes volumes without a machine | A command killed after it made the volume leaves one that is paid for, for ever |

Not in it: R2 being down or losing a file, and how long anything takes, the limit of the wait for uploads
included; whether Fly does what it says, such as how soon an opened machine gets calls; a lease that runs
out while its command still works; changes of secrets during a deploy; a self-test that passes a bad image; executors
that stop or crash; a machine that is given another image in place (`fly deploy`), which a
blue/green app must never get. An open call that the time limit cuts off counts as ended.

## TenantKeys

It follows one tenant. A command for any other tenant matters too, since it sets the whole of
`GROTZ_REVOKED` again from its copy of the list.

- `DeadStaysDead`: once `remove` or `rotate-key` has reported success, a key that worked before never works
  again, on any machine.

| Config | What it shows |
| --- | --- |
| `TenantKeys.today` | The script as it is: with one copy of the list, one command at a time (its lock), kills anywhere and a lost list, it holds |
| `TenantKeys.older-copy` | The script as it is, with a second copy of the list, one command at a time. A tenant is removed on one laptop; a command for another tenant on the other laptop brings its key back |
| `TenantKeys.no-needlist` | Why it refuses without a list: a list begun anew forgets who was revoked |
| `TenantKeys` | With the rules below, it holds for two copies, copied in any direction at any time |
| `TenantKeys.no-unique`, `.no-lease` | Each of those rules is needed |
| `TenantKeys.unmanaged` | `fly secrets import` passes over machines that lack Fly Launch's metadata. On such a one a revoked key goes on working |

The rules that close it, none of them in `tenant.sh`:

- `mark`: each change also sets a secret named `GROTZ_LIST_<number>_<random>`, in the same call as
  `GROTZ_REVOKED`, and unsets the one before. Fly lists names, though not values. The list file keeps the
  name last seen on the app and that of its own pending change; a command that finds another name there
  has an older copy, and refuses.
- `unique`: the random part. Two copies can both make change number 7.
- `lease`: one command at a time over all laptops, from reading the name to the restart.

Not in it: how the proxy reads the list and checks a key (its Go tests), `GROTZ_ROOT` and `init-root`,
tenants with their own app, somebody who changes the app's secrets by hand, and a list file that is
edited by hand.
