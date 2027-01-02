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
| [`BlueGreen`](verification/BlueGreen.tla) | a deploy with two machines, its rerun, a rollback, the clean-up a day later | `OnlyTestedServe`, `SomebodyServes`, `FilesFollow`, `LostAlone`, `OneImage`, `RemovedSafely`, `Ends` | the machine's side of `hold`, `flush`, `durable`, `reopen`, `limit` and `byname` is written (`proxy/drain.go`, `proxy/scale.go`, `proxy/private.go`), with one exception (below); the command isn't written ([#95](https://github.com/tinkworks/grotz/issues/95)) |
| [`TenantKeys`](verification/TenantKeys.tla) | `grotz tenant add`, `rotate-key` and `remove`, on two machines | `DeadStaysDead`, `RemovedStaysRemoved`, `KeyKept`, `SomebodyKnows`, `OwnMarkers`, `NotBlamed` | as the code is, with one known flaw: `.lag-gone` ([#108](https://github.com/tinkworks/grotz/issues/108), 10) |
| [`R2Tier`](verification/R2Tier.tla) | the cache's second tier: disk, uploader, R2, and a client that builds | `TruthfulWhenSaid`, `StaysInR2`, `NothingCorrupt`, `Finishes` | in review ([#67](https://github.com/tinkworks/grotz/issues/67)) |
| [`R2Results`](verification/R2Results.tla) | an action's result in R2, its files there, and the days on which both go | `ServedHasFiles`, `KeptHasFiles`, `CheckedWhenServed` | as the code is ([#94](https://github.com/tinkworks/grotz/issues/94)) |
| [`FairSlots`](verification/FairSlots.tla) | how the proxy shares the machine's slots among tenants, and when executors wake | `NoIdleSlot`, `OneSlotEach`, `NoMoreThanItsSlots`, `OneSlotPerAction`, `CapKept`, `FewestFirst`, `TakeTurns`, `ShareServed`, `ShareAtOnce`, `EveryCallServed`, `ResumedAnswered`, `HeldWakes` | as the code is, with the known limit `.relay` |
| [`ExecutorLink`](verification/ExecutorLink.tla) | how an executor and the main machine agree on their image: the greeting on the private link, wake requests, a main machine that is replaced in place | `OneImage`, `OwnResults`, `OwnFiles`, `NotBlamed`, `WorkServed`, `UselessStops`, `StartEnds`, `AllDeployed` | as the code is ([#137](https://github.com/tinkworks/grotz/pull/137)): `proxy/private.go`, `proxy/forward.go`, `proxy/scale.go`, `start-executor.sh` |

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

The code departs from `hold` in one case, which the spec doesn't have. A build doesn't wait for ever for a slow R2: a
held machine gives a result out after 30 s, and a drain ends 10 minutes after its limit. The machine then no longer says
that it is saved, so the command mustn't take it as saved. But if the other machine serves already, a build can have a
result whose files that one doesn't find, and runs the action again or fails.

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
| `byname`: an executor is given the machine's own private name | The app's name leads to both machines. An executor that reaches the other one is refused and stops (`proxy/private.go`, since [#137](https://github.com/tinkworks/grotz/pull/137)), though its own machine has work. The spec doesn't have that check, so there it runs the other machine's action |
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

What `grotz tenant add`, `rotate-key` and `remove` do (`crates/grotz/src`), step by step. It follows one tenant. A
command for any other tenant matters too, since it sets the whole of `GROTZ_REVOKED` again from its copy of the list.
There are two machines, each with a list file, which can be copied, lost, or merged by hand as the tool's message says,
while no command runs on either.
A command can stop before any step, and a call to Fly can fail whether or not it did its work.

- `DeadStaysDead`: once `remove` or `rotate-key` has reported success, a key that worked before never works
  again, on any machine of the app.
- `RemovedStaysRemoved`: once `remove` has reported success, no key of the tenant works until an `add` or `rotate-key`
  that comes after it. This is more: an earlier `add` can have stopped with a key that never worked yet.
- `KeyKept`: a key that `add` or `rotate-key` has reported works until a command changes it that is for that tenant or
  names it, or until a merge. Every command sets the whole list, so it also finishes other tenants' changes that had
  stopped, and it names those tenants. Left out are keys that were reported while a merged file on the other machine said
  otherwise of the tenant (`sure` in the spec): see `.merged-halfway`. With two commands at a time, so are keys that were reported while a command
  that changes the tenant ran on the other machine: that one has the last word.
- `SomebodyKnows`: two commands at the same time can undo what one of them reported. Then the last word of at least one
  machine isn't success. Only while Fly's list is up to date: see `.lag-unsaid`.
- `OwnMarkers`: a file knows every marker that the app has, so with one machine it is never taken for an older copy.
- `NotBlamed`: with one machine, no command stops because "another machine" changed the list. Only while Fly's list is
  up to date: see `.lag-gone`. `NoStranger` is what holds without that: it is said only of a marker that is gone,
  never of one that came.

With one command at a time, and a list of secrets from Fly that is up to date, `TenantKeys.cfg` shows the first three,
and `.one` these, `OwnMarkers` and `NotBlamed`. `.overlap` shows `SomebodyKnows`. While Fly's list is behind, `DeadStaysDead`,
`RemovedStaysRemoved`, `OwnMarkers` and `NoStranger` still hold (`.lag`, `.lag-one`). The main config has two machines of the app; the
others have one, as `fly secrets import` restarts all alike, but for `.unmanaged`. What the tool doesn't keep:

| Config | What happens |
| --- | --- |
| `.lag-gone` | Known flaw ([#108](https://github.com/tinkworks/grotz/issues/108), 10), with one machine. A change is live, but the call that removes the older marker fails after it did so, and Fly's list still shows that marker. The next command begins with that list, which catches up before the command sets anything. It stops and says that another machine is changing the app's list. Run again, it works |
| `.lag-key` | `add` of a tenant that the file has as live sets nothing. With an older file, or a new one, and an old list of Fly's, it reports a key that doesn't work |
| `.lag-unsaid` | The same with nobody told, and with one command at a time too. `remove` sets the list and says that it may not be live, as Fly's list doesn't show it yet. An older file is copied over that machine's, and `add` there reports that the key works |
| `.merged-halfway` | `remove` stops on one machine before it sets anything, and that file is merged with the other machine's. The tenant is revoked in it, but the merged line doesn't say that this isn't finished. Before the file is copied over, `add` on the other machine reports that the key works. The next command on the first, for any tenant, ends the key and doesn't name the tenant. Without the merge it does |
| `.undone`, `.undone-key` | Two commands at the same time: a revoked key works again, or a tenant loses its key. Hence one machine at a time |
| `.unmanaged` | `fly secrets import` passes over machines that lack Fly Launch's metadata. On such a one a revoked key goes on working |

The tool's own rules, each left out once (`.no-<rule>`):

| Rule | Without it |
| --- | --- |
| `needfile`: no file here, but the app has a list: refuse | A list begun anew forgets who was revoked |
| `fits`: a marker that the file doesn't know: refuse | An older copy brings a revoked key back, or takes a tenant's new key (`.no-fits-key`) |
| `unique`: a marker has a random part | Two files both make number 1, and one passes for the other |
| `newgen`: a tenant that comes back gets the next generation | It gets its old key |
| `setfirst`: the older markers are removed after the new one is set | A stop in between leaves an app without a marker, and an older copy passes |
| `nextfirst`: the file knows a marker before the app has it | After a stop, the file doesn't know its own marker |
| `after`: success only after a look at the app's markers | Two commands at once both report success |
| `revokedwins`, `highergen`: how two files are merged | The merge brings a revoked key back |
| `mergednext`: a merged file counts as not finished | `rotate-key` sets the list, but `fly` fails and the machine doesn't restart. After a merge, `add` reports the new key, which doesn't work yet |
| `keepnext`: the file keeps the markers of changes that weren't finished, until Fly's list shows them | A change is set, but `fly` fails and its list doesn't show the marker yet. The rerun drops that marker, and later `grotz` blames another machine |
| `setagain`: `remove` always sets the list | On one machine `add` stops before it sets anything. On another, `remove` says "is revoked already". The next command on the first makes the new key work |
| `named`: a command names the other tenants whose change it finishes | It ends a key that was reported as working, and doesn't say so |

The look right before the list is set (`CheckBefore`) is in the model, but no claim needs it: it makes a clash rarer.

Not in it: a copy or a merge while a command runs. A file copied in the middle of a change knows that change's marker, so
a command with the copy doesn't look like a stranger's, and both can report success though one undid the other. Nor
is an answer of Fly's that is older than one it gave before (the model's list is behind for everybody, and then
up to date for everybody; otherwise an older copy could pass, and only the look afterwards would tell); a change that Fly
makes only after it said that it failed; the first change
on an app that has a list but no marker, which takes the file for the newest; what the messages say beyond success, clash and "may not be live"; `show` and `list`; `GROTZ_ROOT` and `init-root`; how the
proxy reads the list (its Go tests); changes by hand, but for a merge.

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
in which a failed file is remembered, are assumed. So is that the client may begin again as often as it has to, so `Finishes` doesn't say that a
build with Bazel's 6 tries passes. That a bucket which promises what it doesn't have is shut out in time is only
tested, for waits in the queue of up to 5 minutes (`TestStorePromisesInTheQueue`), and not for promises older than 30 minutes. Nor are there several clients at once, files of different sizes,
parts of a file, when the breaker opens and closes, or results (`R2Results` has those). The disk loses files at most twice, as a build that
loses them for ever can't end.

## R2Results

One action runs, its files are copied to R2, and then its result. The disk is lost at any time, with or without the
store's list of what it copied. R2 deletes every object when it is four days old. A build gets the result from R2 and
reads the files, on the same day or the next.

- `ServedHasFiles`: a result that is served from R2 has its files in R2 until the build has read them.
- `KeptHasFiles`: so does every result in R2 that a build could still get.
- `CheckedWhenServed`: when a result is served, each of its files is on the disk or in R2, even if somebody deletes files
  in the bucket.

The first two hold without Buildfarm's own look at the files, and the last one needs it.

| Config | What it shows |
| --- | --- |
| `.nowait` | A result that is stored before its files is served without them |
| `.ownday` | A file can be in R2 for days when a new result names it. If the result counts from its own day, the file goes first |
| `.emptied`, `.unchecked` | Files deleted by hand: Buildfarm looks for them first. Without that, the result is served |

Not in it: tenants and images, which are in the object's name (Go tests and `test/r2.sh`); objects that went bad;
a wrong `R2_EXPIRE_DAYS`; a list that says a file is there after somebody deleted it, but for `.emptied`; a build that reads a file more than
a day after it got the result; two results for one action, of which either may stay; that the code finds all the
files that a result names.

## FairSlots

The proxy forwards only as many Execute calls as the machines awake can work on, and holds the rest. A free slot
goes to the tenant with the fewest, and between equals to the one that was served least recently. Calls for one
action share a slot. A slot can be taken without any work behind it, for ever: by an action that no machine can
run, or by a client that keeps asking. So once a call has waited too long (30 s), each tenant gets its even share
(the cap divided by the tenants that wait or have a slot, at least 1) above the cap, until a slot is free again.

Buildfarm goes on with an action whose callers have all gone. So the proxy stays on the line in their place, and the
action keeps its slot until it ends ([#106](https://github.com/tinkworks/grotz/issues/106)). A caller that comes back,
with Execute or with WaitExecution, is matched to that slot.

- `NoMoreThanItsSlots`: of no tenant are more actions at work than it has slots, whatever its callers do.
  `OneSlotPerAction`: and no action takes two.
- `NoIdleSlot`: no call is held while a slot is free, so a tenant alone gets every slot.
- `OneSlotEach`: no slot is leaked, and forwarded calls for the same work have exactly one.
- `CapKept`: a call goes above the cap only if its tenant has no more than its even share with it.
- `ShareServed`: nobody waits for ever with less than its even share, even if no other call ever ends.
  `ShareAtOnce`: after the first wait, what a tenant lacks it gets at once, and not one call for each wait.
- `FewestFirst`, `TakeTurns`: the two halves of the rule for a free slot.
- `EveryCallServed`: every held call is forwarded in the end or its client leaves, if no action is asked for without a
  break for ever. Callers with WaitExecution, and the proxy's own calls, count there too: they now share the action's
  slot instead of taking another, so they can hand it on for ever just as Execute calls can (`.relay`).
- `ResumedAnswered`: a call that came back with WaitExecution is answered or its client leaves, if actions end. It
  never waits for a slot, so it needs nothing from other callers.
- `HeldWakes`: while calls are held, an executor wakes.

| Config | What it shows |
| --- | --- |
| `.arrival` | The rule before: a tie went to the call that came first, so a tenant with many calls waiting got slot after slot |
| `.fifo`, `.tie` | First in, first out isn't fair, and a tie that always goes the same way starves a tenant |
| `.cancelled` | As it was: when a slot is free as soon as the caller leaves, a tenant has more actions at work than slots |
| `.resume` | As it was: a call that broke off comes back with WaitExecution above the cap, as its slot went to another |
| `.twice` | A WaitExecution must be matched with its action's slot, or the action takes two |
| `.leak` | A call that leaves as it is let through must give its slot back |
| `.nohandover` | A slot must go to another call for the same action when its owner ends |
| `.nowake` | The scaler must count held calls, as Buildfarm's own queue stays empty |
| `.overcap` | One slot too many with two machines is noticed |
| `.stuck`, `.noshare` | Calls that never end don't keep others from their share; without the rule they do |
| `.relay` | Known limit: calls for one action that never stop keep its slot, and their own tenant's others wait |

`.arrival`, `.fifo`, `.tie` and `.resume` leave the even share out, so that each shows only its own rule.

Not in it: time, so neither how long a call waits (any wait may be too long) nor how long an executor stays awake;
the keepalives of held calls; what Buildfarm does with the calls above the cap, which join the end of its queue; the
time limit for a slot without a caller (65 minutes, longer than an action may run), after which an action counts as
ended, so one that no machine can run is given up; a restart of the proxy or of Buildfarm, after which the proxy
counts an action again only once somebody asks for it; an action that Buildfarm runs twice at the same time; an
executor that is asked to wake and never comes; how many slots a machine should have; more than two tenants. The
quick configs have three or four calls, the slow ones five.

## ExecutorLink

`deploy.yml` replaces the main machine in place, and the executors after it. In between, and when the main machine is
put back, an executor can have another compiler than the main machine, which actions don't name. So each connection
of the private link begins with a greeting: the executor says its image, and the main machine passes nothing on unless
that is its own. The spec has a main machine that gets any image at any moment or restarts with its own; its ports,
which are open long before anything reads them; the connections to Valkey and to the worker's files; wake requests,
their 409, and the 5 minutes after it; and a deploy of each executor, at once or when it sleeps. An image is a compiler
and whether it has the greeting, so either side can be from before it. Whatever has a time limit can reach it at any moment.

- `OneImage`: an executor runs actions only of a main machine with its compiler.
- `OwnResults`, `OwnFiles`: the main machine has only results and files of its own compiler, also when an action was in
  hand as it changed.
- `NotBlamed`: an executor stops for another image only if the main machine had another one since the executor
  started. So a plain restart never does that, in whatever order the ports open.
- `WorkServed`: an action that waits for an executor gets one.
- `UselessStops`, `StartEnds`: an executor that the main machine refuses stops, or is deployed, and no start lasts for ever.
- `AllDeployed`: in the end every executor has the main machine's image, though the deploy waits until each sleeps.

The last four are of a main machine that is replaced, or restarts during a build, finitely often. They assume of
Buildfarm's worker that it gives up an action whose result it can't write. That a start ends which doesn't reach Valkey
(`.no-startends`) is half Buildfarm's: its worker gave up by itself after 20 to 40 s with no main machine, with one whose
ports are open but unread, and with one that went away during the start. But one that lost the network at the moment
it subscribed was still waiting after 5 minutes (#140), so `start-executor.sh` ends a worker whose own port isn't open
after 100 s. It opens that port before it lists its cache. `WorkServed` also assumes that a start which the main
machine lets in succeeds in the end: a worker that ends at each start serves nothing. `proxy awake` takes a worker whose
metrics it can't read for a busy one, without a limit: if it has opened its own port but fails to list its cache, the
executor stays on.

| Config | Without the rule |
| --- | --- |
| `.before`, `.before-result` | No greeting, as before #137. An executor that is left on the old image runs the new machine's action, and its result is stored there |
| `.no-valkey`, `.no-valkey-result` | The greeting only on the port of the files: the same. An action that was in hand during the change also reports its result to the new machine |
| `.no-files`, `.no-files-result` | The greeting only on Valkey's port. Files of the old compiler reach the new machine, but no action and no result passes, and files are named by their contents. So this port's greeting isn't what keeps results apart |
| `.no-oneprocess` | One process answers the greeting, and another passes the bytes on: the machine is replaced in between |
| `.no-checkfirst` | Bytes pass before the greeting is checked: the executor takes an action meanwhile |
| `.no-retry` | Silence means another image. A port that is open before anything reads it then stops an executor with the same image |
| `.no-conflict` | A wake request isn't refused. An executor from before the greeting, which hears only silence on the link, is asked to stay as long as work waits. It does nothing, and the deploy waits for its sleep for ever |
| `.no-linkid` | The same with one compiler, if the request doesn't say whether the image has the greeting |
| `.no-expires` | An executor that refused is never asked again, though it has been deployed since |

`.two` and `.liveness-two` (slow) have two executors.

No config shows that an executor must stop at once when it is refused, on the link or with a 409: without either stop
everything above still holds, because an executor that gets no work stops when it has idled long enough. The stops save that time.

Not in it: how long anything takes, such as work that waits up to 5 minutes for an executor that refused and was deployed right
after; two deploys at a time, or one that stops half way and isn't run again (its executors stay refused); an executor
that is given one machine's own name (`MAIN_IS_ONE_MACHINE`), which goes on after another machine's wake request; an address
that isn't in `PRIVATE_ALLOW`; a greeting that arrives in pieces; a `proxy forward` that fails; the cache on the
executor's volume, and what the main machine has in R2; the main machine's own worker, which can take the work too; that
the image id names all that can change a result.
