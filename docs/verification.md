# Verification

Some of grotz is a procedure of several parts, each of which can stop at any point: a deploy, a change of
keys. Tests try a few orders of events. These specifications are checked in every order, with
[tlala](https://github.com/tinkworks/tlala), which reads TLA+.

```bash
scripts/verify.sh                                  # what CI runs, some seconds
scripts/verify.sh all                              # the slow configs too, minutes
bin=$(scripts/verify.sh tlala)                     # the pinned tlala, for anything else
"$bin" check docs/verification/BlueGreen.tla --config docs/verification/BlueGreen.no-lease.cfg
```

The last one prints a counterexample, state by state. CI runs `scripts/verify.sh` in the job `lint`. It
downloads tlala's release once (version in `ci/tools.txt`, SHA-256 in `ci/tools.sha256`).

| Spec | What it is of | What it claims | State of the code |
| --- | --- | --- | --- |
| [`BlueGreen`](verification/BlueGreen.tla) | a deploy with two machines, its rerun, a rollback, the clean-up a day later | `OnlyTestedServe`, `SomebodyServes`, `FilesFollow`, `LostAlone`, `OneImage`, `RemovedSafely`, `Ends` | not written yet ([#95](https://github.com/tinkworks/grotz/issues/95)) |
| [`TenantKeys`](verification/TenantKeys.tla) | `tenant.sh`'s `add`, `rotate-key` and `remove` of pool tenants | `DeadStaysDead` | holds for one copy of the list (`TenantKeys.today.cfg`); the rest is for [#97](https://github.com/tinkworks/grotz/issues/97) |
| [`R2Tier`](verification/R2Tier.tla) | the cache's second tier: disk, uploader, R2, and a client that builds | `TruthfulWhenSaid`, `StaysInR2`, `NothingCorrupt`, `Finishes` | in review ([#67](https://github.com/tinkworks/grotz/issues/67)) |
| [`FairSlots`](verification/FairSlots.tla) | how the proxy shares the machine's slots among tenants, and when executors wake | `NoIdleSlot`, `OneSlotEach`, `CapKept`, `FewestFirst`, `TakeTurns`, `EveryCallServed`, `HeldWakes` | in review ([#91](https://github.com/tinkworks/grotz/issues/91)) |

## How it is laid out

`<Spec>.tla` has `<Spec>.cfg`, where all rules hold, and a `<Spec>.<name>.cfg` for each variant.
`models.tsv` lists the configs with the result each must have, and `models-slow.tsv` those too slow for CI. Most must fail: each leaves out one rule,
which shows that the rule is needed and that the spec would notice. A config that is in neither list is an
error. A list has the form of `tlala check-all`, which 0.1.7 doesn't have yet.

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
  in R2, but for those a crash took first. `LostAlone`: a crash takes such files only while its machine is the only
  open one.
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

**The exception.** Before a deploy, blue gives a result at once and copies its files to R2 afterwards. If it crashes in
between, they are gone, and no rule of a deploy brings them back (`BlueGreen.crash.cfg`). The same happens without a
deploy, as a crash empties the disk. So the deploy goes on, and the build has to run those actions again. The code of #95
must not take the empty queue of a restarted blue for "all is in R2": it notices that blue has started anew since the
deploy began, says so in its log, tells it to hold again if it doesn't, and goes on. Its test kills blue during that wait,
with a build running.

Not in it: what a build does about files that a crash took; R2 being down or losing a file, and how long anything takes, the limit of the wait for uploads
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

## R2Tier

One client builds as Bazel does: it asks which inputs are there, uploads the missing ones, and has the
action run, which reads them all. If one can't be read, it begins again. Meanwhile the disk loses files, the
machine crashes, objects expire or go bad, and R2 is up, down, or answers a HEAD and nothing else.

- `TruthfulWhenSaid`: a file that is said to be present is on the disk or in the bucket at that moment.
- `StaysInR2`: if it was the bucket that had it, it is still there when the action reads it, neither expired nor
  deleted. It can have gone bad. Nothing is promised of a file that was only on the disk.
- `NothingCorrupt`: no action reads a corrupt input.
- `Finishes`: the build ends, even if R2 or the uploader stands still for ever.

| Config | The rule it leaves out |
| --- | --- |
| `.unasked` | "Present" only for what a HEAD or an upload has just found in the bucket |
| `.nomargin` | An object that will expire soon is "missing" |
| `.latedelete` | A reader never deletes an object. Before, it deleted a corrupt one, and a second reader's late deletion took the good copy that had replaced it |
| `.nohash` | What comes from the bucket is hashed |
| `.fullqueue` | A full upload queue drops a file, and doesn't make the upload wait |
| `.nolimit` | A HEAD that takes too long means "missing" |
| `.forgets` | A file that couldn't be read is "missing" for a while, whatever a HEAD says |
| `.breaker` | So is one whose read the open breaker ended before R2 was asked |

Not in it: time. That the day's margin outlasts a build, and that a client asks again within the minute
in which a failed file is remembered, are assumed. Nor are there several clients at once, files of different sizes,
parts of a file, when the breaker opens and closes, or the action cache. The disk loses files at most twice, as a build that
loses them for ever can't end.

## FairSlots

The proxy forwards only as many Execute calls as the machines awake can work on, and holds the rest. A free slot
goes to the tenant with the fewest, and between equals to the one that was served least recently. Calls for one
action share a slot.

- `NoIdleSlot`: no call is held while a slot is free, so a tenant alone gets every slot.
- `OneSlotEach`: no slot is leaked, and forwarded calls for the same work have exactly one.
- `CapKept`: no Execute call goes above the cap. WaitExecution may.
- `FewestFirst`, `TakeTurns`: the two halves of the rule for a free slot.
- `EveryCallServed`: every held call is forwarded in the end or its client leaves, if no action is asked for without a
  break for ever.
- `HeldWakes`: while calls are held, an executor wakes.

| Config | What it shows |
| --- | --- |
| `.arrival` | The rule before: a tie went to the call that came first, so a tenant with many calls waiting got slot after slot |
| `.fifo`, `.tie` | First in, first out isn't fair, and a tie that always goes the same way starves a tenant |
| `.leak` | A call that leaves as it is let through must give its slot back |
| `.nohandover` | A slot must go to another call for the same action when its owner ends |
| `.nowake` | The scaler must count held calls, as Buildfarm's own queue stays empty |
| `.overcap` | One slot too many with two machines is noticed |
| `.resume` | Known limit: a WaitExecution after a broken connection goes above the cap |
| `.twice` | Known limit: an action takes two slots when one of its two callers comes back with WaitExecution |
| `.relay` | Known limit: calls for one action that never stop coming keep its slot for ever |

Not in it: time, so neither how long a call waits nor how long an executor stays awake; the keepalives of held calls;
a restart of the proxy or of Buildfarm; an executor that is asked to wake and never comes; how many slots a machine
should have; more than two tenants. The quick configs have three or four calls, the slow ones five.
