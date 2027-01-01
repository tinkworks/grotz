----------------------------- MODULE TenantKeys -----------------------------
(* The keys of pool tenants (tenant.sh's add, rotate-key and remove).        *)
(* docs/verification.md says what each config checks and what is left out.   *)
(*                                                                           *)
(* One tenant is followed. Its key of generation N works as long as the app  *)
(* says N, or says nothing and N is 0. What the app is told is made from a   *)
(* list file and replaced whole (Fly gives no secret back), so a command for *)
(* any other tenant repeats what this file says of this one.                 *)
(*                                                                           *)
(* Each rule that could make this safe has a name, and Has is the set of     *)
(* those that hold. Today's script has "needlist" alone.                     *)
EXTENDS Naturals

CONSTANTS
    Places,     \* where a copy of the list file is: laptops, a backup
    Servers,    \* the app's Fly machines
    Unmanaged,  \* those of them that `fly secrets import` passes over
    MaxGen, MaxCommands, MaxFaults,
    Has,        \* the rules that hold
    None

Rules == {
    "needlist",  \* no list file here, but the app has been told one: refuse
    "mark",      \* each change also sets a secret whose name has the change's number. Names can be read.
                 \* Another number on the app than this file knows: refuse, it is an older copy
    "unique",    \* and that name has a random part too, as two copies can both make change number 7
    "lease" }    \* one command at a time, wherever it runs, from reading the names to the end

ASSUME Has \subseteq Rules /\ Unmanaged \subseteq Servers

NoKey == MaxGen + 1     \* what the app says of a revoked tenant
NoMark == [n |-> 0, r |-> 0]
Fresh == [there |-> TRUE, gen |-> 0, revoked |-> FALSE, pending |-> None, base |-> NoMark, mine |-> NoMark]
Missing == [Fresh EXCEPT !.there = FALSE]

VARIABLES
    list,     \* each place's file: generation, revoked, the change that may not be on the app yet,
              \* the newest mark this file has seen there, and its own pending change's
    app,      \* the secret: a generation, NoKey, or None as long as it was never set
    mark,     \* the newest mark on the app, set in one call with the secret
    runs,     \* what each running machine was started with
    doing,    \* each place's command: None, or where it is
    worked,   \* generations whose key has worked
    dead,     \* generations that a command has reported as not working any more
    commands, faults

vars == <<list, app, mark, runs, doing, worked, dead, commands, faults>>

Init ==
    /\ list = [p \in Places |-> Fresh]
    /\ app = None
    /\ mark = NoMark
    /\ runs = [s \in Servers |-> 0]
    /\ doing = [p \in Places |-> None]
    /\ worked = {0}
    /\ dead = {}
    /\ commands = 0
    /\ faults = 0

Value(l) == IF l.revoked THEN NoKey ELSE l.gen
Told == IF app = None THEN 0 ELSE app

Same(a, b) == IF "unique" \in Has THEN a = b ELSE a.n = b.n

MayStart(p) ==
    /\ commands < MaxCommands
    /\ doing[p] = None
    /\ "lease" \in Has => \A q \in Places : doing[q] = None
    /\ list[p].there \/ "needlist" \notin Has \/ app = None
    /\ "mark" \in Has => Same(mark, list[p].base) \/ Same(mark, list[p].mine)

\* The list file is changed first, whole or not at all. The same change run again keeps its mark.
Begin(p, what, gen, revoked, again) ==
    /\ commands' = commands + 1
    /\ list' = [list EXCEPT ![p] =
         [there |-> TRUE, gen |-> gen, revoked |-> revoked, pending |-> what,
          base |-> mark,
          mine |-> IF again THEN @.mine ELSE [n |-> mark.n + 1, r |-> commands + 1]]]
    /\ doing' = [doing EXCEPT ![p] = [what |-> what, at |-> "set"]]
    /\ UNCHANGED <<app, mark, runs, worked, dead, faults>>

Remove(p) ==
    /\ MayStart(p)
    /\ IF list[p].revoked /\ list[p].pending = None
         \* "is revoked already": success, and the app isn't asked.
         THEN /\ dead' = dead \cup worked
              /\ commands' = commands + 1
              /\ UNCHANGED <<list, app, mark, runs, doing, worked, faults>>
         ELSE Begin(p, "remove", list[p].gen, TRUE, list[p].pending = "remove")

Rotate(p) ==
    /\ MayStart(p)
    /\ list[p].there /\ ~list[p].revoked
    /\ LET again == list[p].pending = "rotate"
       IN  /\ again \/ list[p].gen < MaxGen
           /\ Begin(p, "rotate", IF again THEN list[p].gen ELSE list[p].gen + 1, FALSE, again)

Add(p) ==
    /\ MayStart(p)
    /\ \/ list[p].revoked /\ list[p].gen < MaxGen /\ Begin(p, "add", list[p].gen + 1, FALSE, FALSE)
       \/ ~list[p].revoked /\ list[p].pending # None /\ Begin(p, "add", list[p].gen, FALSE, TRUE)

\* A change of another tenant. This one's pending change goes along.
Other(p) ==
    /\ MayStart(p)
    /\ Begin(p, "other", list[p].gen, list[p].revoked, FALSE)

SetSecret(p) ==
    /\ doing[p] # None /\ doing[p].at = "set"
    /\ app' = Value(list[p])
    /\ mark' = list[p].mine
    /\ worked' = worked \cup ({Value(list[p])} \ {NoKey})
    /\ doing' = [doing EXCEPT ![p].at = "restart"]
    /\ UNCHANGED <<list, runs, dead, commands, faults>>

\* `fly secrets import` also restarts the machines, which is what makes them read the secret.
Restart(p) ==
    /\ doing[p] # None /\ doing[p].at = "restart"
    /\ runs' = [s \in Servers |-> IF s \in Unmanaged THEN runs[s] ELSE Told]
    /\ doing' = [doing EXCEPT ![p].at = "report"]
    /\ UNCHANGED <<list, app, mark, worked, dead, commands, faults>>

\* The change is marked as live in the file, and the command reports success.
Report(p) ==
    /\ doing[p] # None /\ doing[p].at = "report"
    /\ list' = [list EXCEPT ![p].pending = None, ![p].base = list[p].mine]
    /\ dead' = CASE doing[p].what = "remove" -> dead \cup worked
                 [] doing[p].what = "rotate" -> dead \cup (worked \ {list[p].gen})
                 [] OTHER -> dead
    /\ doing' = [doing EXCEPT ![p] = None]
    /\ UNCHANGED <<app, mark, runs, worked, commands, faults>>

Fault == faults < MaxFaults /\ faults' = faults + 1

\* Also an import that fails: the command stops there.
Kill(p) ==
    /\ Fault
    /\ doing[p] # None
    /\ doing' = [doing EXCEPT ![p] = None]
    /\ UNCHANGED <<list, app, mark, runs, worked, dead, commands>>

Lose(p) ==
    /\ Fault
    /\ doing[p] = None
    /\ list' = [list EXCEPT ![p] = Missing]
    /\ UNCHANGED <<app, mark, runs, doing, worked, dead, commands>>

\* Somebody copies the file, in either direction: a backup, a second laptop, a restore.
Copy(p, q) ==
    /\ Fault
    /\ p # q /\ doing[p] = None /\ doing[q] = None /\ list[p].there
    /\ list' = [list EXCEPT ![q] = list[p]]
    /\ UNCHANGED <<app, mark, runs, doing, worked, dead, commands>>

\* A machine stops and starts by itself, and reads the secret again.
Reboot(s) ==
    /\ runs[s] # Told
    /\ runs' = [runs EXCEPT ![s] = Told]
    /\ UNCHANGED <<list, app, mark, doing, worked, dead, commands, faults>>

Next ==
    \/ \E p \in Places :
         \/ Remove(p) \/ Rotate(p) \/ Add(p) \/ Other(p)
         \/ SetSecret(p) \/ Restart(p) \/ Report(p)
         \/ Kill(p) \/ Lose(p)
         \/ \E q \in Places : Copy(p, q)
    \/ \E s \in Servers : Reboot(s)

Spec == Init /\ [][Next]_vars

\* Once `remove` or `rotate-key` has reported success, the old key never works again, on any machine.
DeadStaysDead == \A s \in Servers : runs[s] \notin dead
=============================================================================
