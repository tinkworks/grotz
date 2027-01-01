----------------------------- MODULE TenantKeys -----------------------------
(* The keys of pool tenants: `grotz tenant add`, `rotate-key` and `remove`   *)
(* (crates/grotz/src: tenant.rs, plan.rs, live.rs and tenants.rs).           *)
(* docs/verification.md says what each config checks and what is left out.   *)
(*                                                                           *)
(* One tenant is followed. Its key of generation N works if the app says N,  *)
(* or says nothing of it and N is 0. What the app is told is made from a     *)
(* list file and replaced whole, so a command for any other tenant repeats   *)
(* what this file says of this one.                                          *)
(*                                                                           *)
(* A marker is a secret whose name says which list the app has. A change     *)
(* sets the list and a new marker in one call, and removes the older markers *)
(* in a second one. Names can be read, values can't.                         *)
(*                                                                           *)
(* Each rule has a name. A config that puts it in Without drops the rule.    *)
EXTENDS Naturals

CONSTANTS
    Places,     \* machines with a list file
    Servers,    \* the app's Fly machines
    Unmanaged,  \* those of them that `fly secrets import` passes over
    MaxGen, MaxCommands, MaxFaults,
    Lags,       \* Fly's list of secrets can be behind
    Without,    \* rules left out
    None

Rules == {
    "needfile",   \* no list file here, but the app has a list: refuse
    "fits",       \* a marker on the app that this file doesn't know: refuse
    "unique",     \* a marker has a random part, as two files can make the same number
    "newgen",     \* `add` of a revoked tenant gives the next generation
    "setfirst",   \* the older markers go in a second call, after the new one is there
    "nextfirst",  \* the file knows the new marker before the app has it
    "after",      \* success only if the app then shows the new marker and no stranger's
    "revokedwins",\* in a merged file a tenant is revoked if it is in either
    "highergen",  \* and it has the higher of its two generations
    "mergednext", \* a merged file counts as not finished, so that the next command sets it
    "keepnext",   \* the file keeps the markers of changes that weren't finished, until Fly's list shows them
    "setagain",   \* `remove` always sets the list, also if the file has the tenant as revoked
    "named",      \* a command that finishes another tenant's change says whose, and what becomes of its key
    "single" }    \* one command at a time on all machines. The tool can't see to it: a person does

ASSUME Without \subseteq Rules /\ Unmanaged \subseteq Servers /\ Lags \in BOOLEAN
Has(rule) == rule \notin Without

VARIABLES
    list,     \* each place's file, or what is there instead: see Fresh
    app,      \* GROTZ_REVOKED: a generation, NoKey, or None as long as it was never set
    marks,    \* the markers on the app
    shown,    \* the markers in Fly's list of secrets, and whether GROTZ_REVOKED is in it
    runs,     \* what each running machine was started with
    doing,    \* each place's command: None, or how far it is
    word,     \* how each place's last command ended: "none" yet, "done", "unsure", or blaming another machine:
              \* "clash" after the list was set, "changing" or "gone" before (see CheckBefore)
    worked,   \* generations whose key has worked
    dead,     \* those that `remove` or `rotate-key` has reported as not working any more
    told,     \* the generation that was last reported as working, or None once a command says that it changes that
    removed,  \* `remove` has reported success, and no `add` or `rotate-key` was asked for since
    sure,     \* when that was reported, no other file said otherwise: see Undisputed
    commands, faults

vars == <<list, app, marks, shown, runs, doing, word, worked, dead, told, removed, sure, commands, faults>>
ghosts == <<worked, dead, told, removed, sure>>

NoKey == MaxGen + 1     \* what the app says of a revoked tenant
Fresh == [there |-> TRUE, state |-> "unlisted", gen |-> 0, unfinished |-> None, onapp |-> {}, next |-> {}]
Missing == [Fresh EXCEPT !.there = FALSE]

Init ==
    /\ list = [p \in Places |-> Fresh]
    /\ app = None
    /\ marks = {}
    /\ shown = [marks |-> {}, set |-> FALSE]
    /\ runs = [s \in Servers |-> 0]
    /\ doing = [p \in Places |-> None]
    /\ word = [p \in Places |-> "none"]
    /\ worked = {0} /\ dead = {} /\ told = None /\ removed = FALSE /\ sure = TRUE
    /\ commands = 0 /\ faults = 0

Value(l) == IF l.state = "revoked" THEN NoKey ELSE l.gen
Told == IF app = None THEN 0 ELSE app
Known(l) == l.onapp \cup l.next

\* tenants.rs: fits. Whether it says "older", "behind" or "lost" makes no difference here: all refuse.
Fits(l, now) == now \subseteq Known(l) /\ ~(now = {} /\ l.onapp # {})

\* plan.rs: newest. The same look at the app gives the names of the markers and of GROTZ_REVOKED.
Accepted(p) ==
    /\ commands < MaxCommands
    /\ doing[p] = None                                            \* the lock, on this machine only
    /\ Has("single") => \A q \in Places : doing[q] = None
    /\ IF list[p].there THEN ~Has("fits") \/ Fits(list[p], shown.marks)
                        ELSE ~Has("needfile") \/ (~shown.set /\ shown.marks = {})

\* tenants.rs: unseen. The markers of changes that weren't finished which Fly's list doesn't show.
Unseen(p) == IF Has("keepnext") THEN list[p].next \ shown.marks ELSE {}

\* One above all of these.
Marker(p) ==
    LET known == shown.marks \cup Unseen(p)
        number == IF known = {} THEN 1 ELSE 1 + (CHOOSE m \in known : \A o \in known : o[1] <= m[1])[1]
    IN  <<number, IF Has("unique") THEN commands + 1 ELSE 0>>

-----------------------------------------------------------------------------
(* plan.rs: plan. First the file gets the change; `what` is None for a change of another tenant. *)

Begin(p, what, state, gen, unfinished) ==
    /\ commands' = commands + 1
    /\ list' = [list EXCEPT ![p] =
         [there |-> TRUE, state |-> state, gen |-> gen, unfinished |-> unfinished,
          onapp |-> shown.marks, next |-> Unseen(p) \cup (IF Has("nextfirst") THEN {Marker(p)} ELSE {})]]
    /\ doing' = [doing EXCEPT ![p] = [what |-> what, at |-> "before", old |-> shown.marks, late |-> Unseen(p), new |-> Marker(p)]]
    /\ word' = [word EXCEPT ![p] = "unsure"]
    /\ told' = IF what = None /\ (unfinished = None \/ ~Has("named")) THEN told ELSE None
    /\ removed' = (removed /\ what = None)
    /\ UNCHANGED <<app, marks, shown, runs, worked, dead, sure, faults>>

\* No other file that the tool would take says otherwise, but for one with a change that stopped: the next command there
\* names the tenant. A merged file has lost that word. And a command that runs there now has said it already.
Undisputed(p, gen) == \A q \in Places \ {p} :
    list[q].there /\ Fits(list[q], marks) /\ (list[q].unfinished = None \/ doing[q] # None) => Value(list[q]) = gen

\* A command with nothing to set: it reports at once.
Report(p, state, newdead, works) ==
    /\ commands' = commands + 1
    /\ list' = [list EXCEPT ![p].there = TRUE, ![p].state = state]
    /\ word' = [word EXCEPT ![p] = "done"]
    /\ dead' = dead \cup newdead
    /\ told' = works
    /\ removed' = (works = None)
    /\ sure' = Undisputed(p, works)
    /\ UNCHANGED <<app, marks, shown, runs, doing, worked, faults>>

\* A command that finishes another's change, or a merged list, sets the whole list again.
Settled(l) == l.unfinished = None /\ l.next = {}

Add(p) ==
    /\ Accepted(p)
    /\ LET l == list[p] IN
       CASE l.state = "unlisted" -> Report(p, "live", {}, 0)
         [] l.state = "revoked" ->
              /\ l.gen < MaxGen
              /\ Begin(p, "add", "live", IF Has("newgen") THEN l.gen + 1 ELSE l.gen, "add")
         [] l.state = "live" /\ Settled(l) -> Report(p, "live", {}, l.gen)
         [] OTHER -> Begin(p, "add", "live", l.gen, l.unfinished)

Rotate(p) ==
    /\ Accepted(p)
    /\ list[p].state = "live"
    /\ IF list[p].unfinished = "rotate"
         THEN Begin(p, "rotate", "live", list[p].gen, "rotate")
         ELSE list[p].gen < MaxGen /\ Begin(p, "rotate", "live", list[p].gen + 1, "rotate")

Remove(p) ==
    /\ Accepted(p)
    /\ IF list[p].state = "revoked" /\ Settled(list[p]) /\ ~Has("setagain")
         THEN Report(p, "revoked", worked, None)
         ELSE Begin(p, "remove", "revoked", list[p].gen, "remove")

Other(p) ==
    /\ Accepted(p)
    /\ Begin(p, None, list[p].state, list[p].gen, list[p].unfinished)

-----------------------------------------------------------------------------
(* live.rs: take_one, the other steps in turn *)

At(p, where) == doing[p] # None /\ doing[p].at = where
Go(p, where) == doing' = [doing EXCEPT ![p].at = where]

Halt(p, how) ==
    /\ doing' = [doing EXCEPT ![p] = None]
    /\ word' = [word EXCEPT ![p] = how]

Fault == faults < MaxFaults /\ faults' = faults + 1

\* Fly's list of secrets after a change: as it is, or as it was.
Listed(now) ==
    \/ shown' = [marks |-> now, set |-> app' # None]
    \/ Lags /\ UNCHANGED shown

\* plan.rs: unexpected. Markers that came or went since the command began.
Unexpected(p, now) == ((now \ doing[p].old) \cup (doing[p].old \ now)) \ doing[p].late

\* The tool says "another machine is changing the app's list" either way: "changing" if a marker came, "gone" if one
\* only went.
CheckBefore(p) ==
    /\ At(p, "before")
    /\ IF Unexpected(p, shown.marks) = {} THEN Go(p, IF Has("setfirst") THEN "set" ELSE "unset") /\ UNCHANGED word
       ELSE Halt(p, IF Unexpected(p, shown.marks) \cap shown.marks # {} THEN "changing" ELSE "gone")
    /\ UNCHANGED <<list, app, marks, shown, runs, ghosts, commands, faults>>

Put(p) ==
    /\ app' = Value(list[p])
    /\ marks' = marks \cup {doing[p].new}
    /\ worked' = worked \cup ({Value(list[p])} \ {NoKey})
    /\ Listed(marks')

\* `fly secrets import` sets both secrets in one call, and restarts the machines.
Set(p) ==
    /\ At(p, "set")
    /\ Put(p)
    /\ runs' = [s \in Servers |-> IF s \in Unmanaged THEN runs[s] ELSE app']
    /\ Go(p, IF Has("after") THEN "after" ELSE "live")
    /\ UNCHANGED <<list, word, dead, told, removed, sure, commands, faults>>

\* It fails: with nothing set, or set and no machine restarted. The look that follows only changes the words.
\* A machine that restarted all the same is Reboot.
Ours(p) == doing[p].old \cup doing[p].late \cup {doing[p].new}
What(p, now) == IF now \ Ours(p) # {} THEN "clash" ELSE "unsure"
SetFails(p) ==
    /\ At(p, "set") /\ Fault
    /\ Put(p) \/ UNCHANGED <<app, marks, shown, worked>>
    /\ Halt(p, What(p, shown'.marks))
    /\ UNCHANGED <<list, runs, dead, told, removed, sure, commands>>

CheckAfter(p) ==
    /\ At(p, "after")
    /\ IF shown.marks \subseteq Ours(p) /\ doing[p].new \in shown.marks
         THEN Go(p, "live") /\ UNCHANGED word
         ELSE Halt(p, What(p, shown.marks))
    /\ UNCHANGED <<list, app, marks, shown, runs, ghosts, commands, faults>>

\* What the command says once its change is live, whatever becomes of the older markers.
Success(p) ==
    /\ Halt(p, "done")
    /\ dead' = CASE doing[p].what = "remove" -> dead \cup worked
                 [] doing[p].what = "rotate" -> dead \cup (worked \ {list[p].gen})
                 [] OTHER -> dead
    /\ told' = CASE doing[p].what \in {"add", "rotate"} -> list[p].gen
                 [] doing[p].what = "remove" -> None
                 [] OTHER -> told
    /\ removed' = (removed \/ doing[p].what = "remove")
    /\ sure' = IF doing[p].what = None THEN sure ELSE Undisputed(p, list[p].gen)

Finished(p, onapp) == list' = [list EXCEPT ![p].unfinished = None, ![p].onapp = onapp, ![p].next = {}]

\* The file says that all is live. It knows the older markers as long as they are there.
Live(p) ==
    /\ At(p, "live")
    /\ IF doing[p].old \cup doing[p].late = {} \/ ~Has("setfirst")
         THEN Finished(p, {doing[p].new}) /\ Success(p)
         ELSE Finished(p, Ours(p)) /\ Go(p, "unset") /\ UNCHANGED <<word, dead, told, removed, sure>>
    /\ UNCHANGED <<app, marks, shown, runs, worked, commands, faults>>

\* Of the late ones, those that Fly's list shows by now.
Older(p) == doing[p].old \cup (doing[p].late \cap shown.marks)
Unset(p) ==
    /\ At(p, "unset")
    /\ marks' = marks \ Older(p)
    /\ UNCHANGED app /\ Listed(marks')
    /\ IF Has("setfirst") THEN Go(p, "last") ELSE Go(p, "set")
    /\ UNCHANGED <<list, runs, word, ghosts, commands, faults>>

\* The older markers are gone or not, and the command reports success: its change is live.
UnsetFails(p) ==
    /\ At(p, "unset") /\ Has("setfirst") /\ Fault
    /\ UNCHANGED app
    /\ (marks' = marks \ Older(p) /\ Listed(marks')) \/ UNCHANGED <<marks, shown>>
    /\ Success(p)
    /\ UNCHANGED <<list, runs, worked, commands>>

Last(p) ==
    /\ At(p, "last")
    /\ Finished(p, {doing[p].new}) /\ Success(p)
    /\ UNCHANGED <<app, marks, shown, runs, worked, commands, faults>>

-----------------------------------------------------------------------------
(* What else happens *)

\* The machine is turned off, or a step fails that changes nothing on the app.
Kill(p) ==
    /\ doing[p] # None /\ Fault
    /\ Halt(p, "unsure")
    /\ UNCHANGED <<list, app, marks, shown, runs, ghosts, commands>>

Lose(p) ==
    /\ doing[p] = None /\ list[p].there /\ Fault
    /\ list' = [list EXCEPT ![p] = Missing]
    /\ UNCHANGED <<app, marks, shown, runs, doing, word, ghosts, commands>>

\* Over what is there: a backup, a second laptop. Only while no command runs on either machine.
Copy(p, q) ==
    /\ p # q /\ doing[p] = None /\ doing[q] = None /\ list[p].there /\ Fault
    /\ list' = [list EXCEPT ![q] = list[p]]
    /\ UNCHANGED <<app, marks, shown, runs, doing, word, ghosts, commands>>

\* tenant.rs: merge. One file of both, made by hand as the message says, while no command runs on either machine.
Merge(p, q) ==
    LET a == list[p]
        b == list[q]
        both == {a.state, b.state}
        known == Known(a) \cup Known(b)
    IN
    /\ p # q /\ doing[p] = None /\ doing[q] = None /\ a.there /\ b.there /\ Fault
    /\ list' = [list EXCEPT ![p] =
         [there |-> TRUE,
          state |-> IF "revoked" \in both /\ (Has("revokedwins") \/ "live" \notin both) THEN "revoked"
                    ELSE IF "live" \in both THEN "live" ELSE "unlisted",
          gen |-> IF (a.gen > b.gen) = Has("highergen") THEN a.gen ELSE b.gen,
          unfinished |-> None,
          onapp |-> IF Has("mergednext") THEN {} ELSE known,
          next |-> IF Has("mergednext") THEN known ELSE {}]]
    \* Not silent: the message says that a tenant with a new key may be revoked again by this. It doesn't say that
    \* it also takes in a rotation that had stopped in one of the files, which ends the key of today.
    /\ told' = IF Value(list'[p]) = told THEN told ELSE None
    /\ UNCHANGED <<app, marks, shown, runs, doing, word, worked, dead, removed, sure, commands>>

CatchUp ==
    /\ shown # [marks |-> marks, set |-> app # None]
    /\ shown' = [marks |-> marks, set |-> app # None]
    /\ UNCHANGED <<list, app, marks, runs, doing, word, ghosts, commands, faults>>

\* A machine stops and starts by itself, and reads the secret again.
Reboot(s) ==
    /\ runs[s] # Told
    /\ runs' = [runs EXCEPT ![s] = Told]
    /\ UNCHANGED <<list, app, marks, shown, doing, word, ghosts, commands, faults>>

Next ==
    \/ \E p \in Places :
         \/ Add(p) \/ Rotate(p) \/ Remove(p) \/ Other(p)
         \/ CheckBefore(p) \/ Set(p) \/ SetFails(p) \/ CheckAfter(p) \/ Live(p) \/ Unset(p) \/ UnsetFails(p) \/ Last(p)
         \/ Kill(p) \/ Lose(p)
         \/ \E q \in Places : Copy(p, q) \/ Merge(p, q)
    \/ CatchUp
    \/ \E s \in Servers : Reboot(s)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Claims *)

\* Once `remove` or `rotate-key` has reported success, the old key never works again, on any machine.
DeadStaysDead == \A s \in Servers : runs[s] \notin dead

\* Once `remove` has reported success, no key of the tenant works until an `add` or `rotate-key` that comes after it.
\* This is more than DeadStaysDead: an `add` from before it can have stopped, with a key that never worked yet.
RemovedStaysRemoved == removed => \A s \in Servers : runs[s] = NoKey

\* A key that `add` or `rotate-key` has reported works until a command for that tenant, or one that names it, changes it.
\* But for one that was reported while a merged file said otherwise: see EveryKeyKept.
Works(gen) == \A s \in Servers : runs[s] = gen
KeyKept == told # None /\ sure => Works(told)

\* Not kept: `remove` stops on one machine before it sets anything. Its file is merged with the other's, which leaves the
\* tenant revoked there but no longer says that this isn't finished. `add` on the other machine says that the key works,
\* as it does. The next command on the first, for any tenant, sets what is in its file, and the key is gone unnamed.
EveryKeyKept == told # None => Works(told)

\* Two commands at once can undo what one of them reported. But then the last word of some machine isn't success.
SomebodyKnows == (DeadStaysDead /\ KeyKept) \/ \E p \in Places : word[p] \notin {"none", "done"}

\* With one machine, no command stops because "another machine" changed the list.
NotBlamed == \A p \in Places : word[p] \notin {"clash", "changing", "gone"}

\* While Fly's list is behind, that can be said, but only for a marker that is gone: its own are never a stranger's.
NoStranger == \A p \in Places : word[p] \notin {"clash", "changing"}

\* A file knows every marker that the app has. With one machine, it is then never taken for an older copy.
OwnMarkers == \A p \in Places : list[p].there => marks \subseteq Known(list[p])
\* (For a file that isn't lost: with an old list of Fly's, a new one can be begun.)
FileStays == \A p \in Places : list[p].there => list'[p].there
=============================================================================
