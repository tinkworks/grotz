----------------------------- MODULE FairSlots -----------------------------
(***************************************************************************)
(* Fair shares of the machine (#91): the proxy forwards only as many       *)
(* Execute calls as the machines awake can work on, and holds the rest     *)
(* (proxy/admit.go). When a slot is free, it goes to the tenant that has   *)
(* the fewest, and between equals to the one that was served least         *)
(* recently. The scaler (proxy/scale.go) wakes executors, counting held    *)
(* calls as queued. Once a call has waited too long, every tenant gets its *)
(* even share above the cap, until a slot is free again.                   *)
(* docs/verification.md says what is claimed and what is left out.         *)
(*                                                                         *)
(* As in the code, calls for the same action take one slot together, a     *)
(* call whose connection broke can come back with WaitExecution while      *)
(* Buildfarm still works on its action, and everything that the code does  *)
(* under its mutex is one step. Time isn't modeled.                        *)
(*                                                                         *)
(* A config with HandsOver, FreesUnseen, CountsHeld or GivesShare FALSE,   *)
(* or another Rule, shows what that guard is for.                          *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Calls,        \* <<tenant, action, number>>: a client's call, which can come again and again
    Slots,        \* for each machine
    Executors,    \* machines that are woken, beside the one that is always awake
    Rule,         \* who gets a free slot: "fewest" (the design), "arrival" (fewest, but a tie goes to the call
                  \* that came first, as it was), "byname" (a tie by name) or "oldest" (first in, first out)
    HandsOver,    \* a slot goes to another call for the same action when the call that has it ends
    FreesUnseen,  \* a call that leaves just as it is let through gives its slot back
    KeepsCap,     \* the cap is Slots for each machine; otherwise one more once there are two
    CountsHeld,   \* the scaler counts held calls as queued
    GivesShare    \* a tenant gets its even share though no slot comes free

\* What the configs use: tenant a has two calls for one action and one for another, tenant b has two.
TwoTenants == {<<"a", 1, 1>>, <<"a", 1, 2>>, <<"a", 2, 1>>, <<"b", 1, 1>>, <<"b", 2, 1>>}

\* Fewer, so that it takes seconds: a's calls are for two actions, or for one, or both.
TwoActions == {<<"a", 1, 1>>, <<"a", 2, 1>>, <<"b", 1, 1>>}
TwoCallers == {<<"a", 1, 1>>, <<"a", 1, 2>>, <<"b", 1, 1>>}
OneAgainstThree == {<<"a", 1, 1>>, <<"a", 1, 2>>, <<"a", 2, 1>>, <<"b", 1, 1>>}

Tenant(c) == c[1]
Action(c) == <<c[1], c[2]>>   \* tenants don't share actions: each has its own namespace (#70)
Tenants == {Tenant(c) : c \in Calls}
Actions == {Action(c) : c \in Calls}

VARIABLES
    state,     \* of each call, see States
    held,      \* the waiting calls, oldest first
    charged,   \* the calls that take a slot
    served,    \* the tenants that were given a slot from the line, the latest one last
    jammed,    \* a call has waited too long, and no slot has come free since
    answered,  \* forwarded calls whose action is done: they are about to end
    broken,    \* calls that broke off while Buildfarm had their action: they know its operation's name
    running,   \* the actions that Buildfarm has
    awake,     \* machines that are awake
    counted    \* as the proxy knows it from the metrics, late

vars == <<state, held, charged, served, jammed, answered, broken, running, awake, counted>>
buildfarm == <<running, awake, counted>>

States == {
    "away",       \* no call
    "waiting",    \* held
    "ready",      \* let through, but its handler hasn't noticed yet
    "forwarded",
    "resumed",    \* forwarded by WaitExecution
    "asks"}       \* broke off while held: Bazel asks for the made-up name with WaitExecution

InFlight(s) == {c \in Calls : s[c] \in {"ready", "forwarded", "resumed"}}

\* What the code calls "work": calls with the same one share a slot. A resumed call is known by its
\* operation's name, not by its action.
Work(s, c) == <<IF s[c] = "resumed" THEN "operation" ELSE "action", Action(c)>>
Mates(s, c) == {d \in InFlight(s) \ {c} : Work(s, d) = Work(s, c)}

Has(slots, t) == Cardinality({c \in slots : Tenant(c) = t})
Waiting(queue) == {queue[i] : i \in 1..Len(queue)}

TypeOK ==
    /\ state \in [Calls -> States]
    /\ Waiting(held) = {c \in Calls : state[c] = "waiting"} /\ Len(held) <= Cardinality(Calls)
    /\ Len(served) <= Cardinality(Tenants) /\ \A i \in 1..Len(served) : served[i] \in Tenants
    /\ charged \subseteq Calls /\ answered \subseteq InFlight(state) /\ broken \subseteq Calls
    /\ running \subseteq Actions
    /\ jammed \in BOOLEAN
    /\ awake \in 1..1 + Executors /\ counted \in 1..1 + Executors

Init ==
    /\ state = [c \in Calls |-> "away"]
    /\ held = <<>> /\ charged = {} /\ served = <<>> /\ jammed = FALSE /\ answered = {} /\ broken = {} /\ running = {}
    /\ awake = 1 /\ counted = 1

-----------------------------------------------------------------------------
\* admit.go: dispatch and join.

First(queue, S) == queue[CHOOSE i \in 1..Len(queue) : queue[i] \in S /\ \A j \in 1..i - 1 : queue[j] \notin S]

\* How recently a tenant was served; 0 for one that never was.
Turn(log, t) == IF \E i \in 1..Len(log) : log[i] = t THEN CHOOSE i \in 1..Len(log) : log[i] = t ELSE 0
Logged(log, t) == Append(SelectSeq(log, LAMBDA u : u # t), t)

Chosen(queue, slots, log) ==
    LET fewest == {c \in Waiting(queue) : \A d \in Waiting(queue) : Has(slots, Tenant(c)) <= Has(slots, Tenant(d))}
    IN  CASE Rule = "fewest" ->
                First(queue, {c \in fewest : \A d \in fewest : Turn(log, Tenant(c)) <= Turn(log, Tenant(d))})
          [] Rule = "arrival" -> First(queue, fewest)
          [] Rule = "oldest" -> queue[1]
          [] Rule = "byname" -> First(queue, IF \E c \in fewest : Tenant(c) = "a"
                                             THEN {c \in fewest : Tenant(c) = "a"} ELSE fewest)

Cap(machines) == Slots * machines + IF KeepsCap \/ machines = 1 THEN 0 ELSE 1

Max(a, b) == IF a > b THEN a ELSE b

\* The even share: of the cap, for each tenant that waits or has a slot.
Even(queue, slots, machines) ==
    Max(1, Cap(machines) \div Max(1, Cardinality({Tenant(c) : c \in Waiting(queue) \cup slots})))
Below(t, queue, slots, machines) == Has(slots, t) < Even(queue, slots, machines)

RECURSIVE Filled(_, _, _, _, _, _)
Filled(s, queue, slots, log, machines, late) ==
    LET free == Cardinality(slots) < Cap(machines)
        still == late /\ ~free
        n == Chosen(queue, slots, log)
    IN  IF queue = <<>> \/ ~(free \/ (still /\ Below(Tenant(n), queue, slots, machines)))
        THEN [state |-> s, held |-> queue, charged |-> slots, served |-> log, jammed |-> still]
        ELSE Filled([c \in Calls |-> IF s[c] = "waiting" /\ Action(c) = Action(n) THEN "ready" ELSE s[c]],
                    SelectSeq(queue, LAMBDA c : Action(c) # Action(n)),
                    slots \cup {n}, Logged(log, Tenant(n)), machines, still)

Fill(s, queue, slots, machines, late) ==
    LET filled == Filled(s, queue, slots, served, machines, late)
    IN  state' = filled.state /\ held' = filled.held /\ charged' = filled.charged
        /\ served' = filled.served /\ jammed' = filled.jammed

\* Fills the free slots. The calls that wait for the same action go along for nothing.
Dispatch(s, queue, slots, machines) == Fill(s, queue, slots, machines, jammed)

\* admit.go: leave. The call is in the state `to` afterwards.
Leave(c, to) ==
    LET s == [state EXCEPT ![c] = to]
        mates == IF c \in charged /\ HandsOver THEN Mates(state, c) ELSE {}
        kept == IF state[c] = "ready" /\ ~FreesUnseen THEN charged ELSE charged \ {c}
    IN  \E heirs \in IF mates = {} THEN {{}} ELSE {{d} : d \in mates} :
            Dispatch(s, SelectSeq(held, LAMBDA d : d # c), kept \cup heirs, counted)

-----------------------------------------------------------------------------
\* The clients.

\* Execute. One that broke off while it was held comes this way too, and has lost its place: the proxy
\* answers its WaitExecution with NOT_FOUND, and Bazel calls Execute again.
Arrive(c) ==
    /\ state[c] \in {"away", "asks"}
    /\ LET s == [state EXCEPT ![c] = "ready"]
       IN  IF Mates(s, c) # {}
           THEN state' = s /\ UNCHANGED <<held, charged, served, jammed>>
           ELSE Dispatch([state EXCEPT ![c] = "waiting"], Append(held, c), charged, counted)
    /\ broken' = broken \ {c}
    /\ UNCHANGED <<answered, buildfarm>>

\* WaitExecution for an action that Buildfarm still has. It is never held.
Resume(c) ==
    /\ state[c] = "away" /\ c \in broken /\ Action(c) \in running
    /\ LET s == [state EXCEPT ![c] = "resumed"]
       IN  state' = s /\ charged' = IF Mates(s, c) = {} THEN charged \cup {c} ELSE charged
    /\ broken' = broken \ {c}
    /\ UNCHANGED <<held, served, jammed, answered, buildfarm>>

\* The client leaves, or its connection breaks, at any moment.
Break(c) ==
    /\ state[c] \in {"waiting", "ready", "forwarded", "resumed"} /\ c \notin answered
    /\ IF state[c] \in {"waiting", "ready"}
       THEN (Leave(c, "away") \/ Leave(c, "asks")) /\ UNCHANGED broken
       ELSE Leave(c, "away") /\ broken' = broken \cup {c}
    /\ UNCHANGED <<answered, buildfarm>>

-----------------------------------------------------------------------------
\* The proxy and Buildfarm.

Forward(c) ==
    /\ state[c] = "ready"
    /\ state' = [state EXCEPT ![c] = "forwarded"]
    /\ running' = running \cup {Action(c)}
    /\ UNCHANGED <<held, charged, served, jammed, answered, broken, awake, counted>>

\* A call has waited too long, and its tenant has less than its share. Any wait may be too long. The code looks
\* at the time in every dispatch, which is this step right after another.
Overdue ==
    /\ GivesShare /\ ~jammed
    /\ \E c \in Waiting(held) : Below(Tenant(c), held, charged, counted)
    /\ Cardinality(charged) >= Cap(counted)
    /\ Fill(state, held, charged, counted, TRUE)
    /\ UNCHANGED <<answered, broken, buildfarm>>

\* An action ends, and all calls that wait for it are answered.
Finish(a) ==
    /\ a \in running
    /\ running' = running \ {a}
    /\ answered' = answered \cup {c \in Calls : Action(c) = a /\ state[c] \in {"forwarded", "resumed"}}
    /\ broken' = {c \in broken : Action(c) # a}
    /\ UNCHANGED <<state, held, charged, served, jammed, awake, counted>>

End(c) ==
    /\ c \in answered
    /\ Leave(c, "away")
    /\ answered' = answered \ {c}
    /\ UNCHANGED <<broken, buildfarm>>

\* The scaler asks again every minute while anything is queued, so one more executor comes up in the end.
Wake ==
    /\ awake < 1 + Executors
    /\ (held # <<>> /\ CountsHeld) \/ Cardinality(running) > Slots * awake
    /\ awake' = awake + 1
    /\ UNCHANGED <<state, held, charged, served, jammed, answered, broken, running, counted>>

\* An executor with nothing to do stops, at any time: how long it waits first isn't modeled.
Stop ==
    /\ awake > 1 /\ Cardinality(running) <= Slots * (awake - 1)
    /\ awake' = awake - 1
    /\ UNCHANGED <<state, held, charged, served, jammed, answered, broken, running, counted>>

\* admit.go: setMachines.
Count ==
    /\ counted # awake /\ counted' = awake
    /\ Dispatch(state, held, charged, awake)
    /\ UNCHANGED <<answered, broken, running, awake>>

Next ==
    \/ Wake \/ Stop \/ Count \/ Overdue
    \/ \E a \in Actions : Finish(a)
    \/ \E c \in Calls : Arrive(c) \/ Resume(c) \/ Break(c) \/ Forward(c) \/ End(c)

\* The proxy goes on. Actions need not end, clients need not take their answers, and no executor need wake.
NothingEnds == Init /\ [][Next]_vars /\ WF_vars(Count) /\ WF_vars(Overdue)

\* Every action ends, and the proxy and the scaler go on. Of the clients only one is sure of anything: one
\* that broke off while it was held asks again.
Spec ==
    /\ Init /\ [][Next]_vars
    /\ WF_vars(Wake) /\ WF_vars(Count) /\ WF_vars(Overdue)
    /\ \A a \in Actions : WF_vars(Finish(a))
    /\ \A c \in Calls : WF_vars(Forward(c)) /\ WF_vars(End(c)) /\ WF_vars(state[c] = "asks" /\ Arrive(c))

-----------------------------------------------------------------------------
\* Nobody waits while a slot is free. So a tenant alone gets every slot.
NoIdleSlot == held # <<>> => Cardinality(charged) >= Slots * counted

\* No slot is leaked and none is forgotten: only forwarded calls have one, and calls for the same work have
\* one together.
OneSlotEach ==
    /\ charged \subseteq InFlight(state)
    /\ \A c \in InFlight(state) : Cardinality(charged \cap ({c} \cup Mates(state, c))) = 1

\* Above the cap an Execute call is let through only when its tenant has no more than its even share with it.
\* The cap falls under what is forwarded when an executor stops, and WaitExecution is let through always.
IsResume == \E c \in Calls : state[c] = "away" /\ state'[c] = "resumed"
CapKept ==
    [][Cardinality(charged') > Cardinality(charged) =>
        \/ Cardinality(charged') <= Slots * counted'
        \/ IsResume
        \/ \A c \in charged' \ charged : Has(charged', Tenant(c)) <= Even(held', charged', counted')]_vars

\* While the slots are jammed, nobody waits with less than its share: what a tenant lacks it gets at once.
ShareAtOnce == jammed => \A c \in Waiting(held) : ~Below(Tenant(c), held, charged, counted)

\* Nobody waits for ever with less than its share, even if no other call ever ends (NothingEnds).
ShareServed ==
    \A t \in Tenants :
        LET lacks == (\E c \in Waiting(held) : Tenant(c) = t) /\ Below(t, held, charged, counted)
        IN  lacks ~> ~lacks

\* A free slot goes to the tenant with the fewest. One step can fill several, so this asks that nobody who
\* got one is more than one ahead of somebody who still waits.
FewestFirst ==
    [][\A c \in Waiting(held) \cap charged', d \in Waiting(held') :
        Has(charged', Tenant(c)) <= Has(charged', Tenant(d)) + 1]_vars

\* Between tenants with equally many, they take turns. Only for steps that fill one slot.
TakeTurns ==
    [][LET new == Waiting(held) \cap charged'
           before == charged' \ new
       IN  Cardinality(new) = 1 =>
             \A c \in new, d \in Waiting(held') :
                 Has(before, Tenant(c)) = Has(before, Tenant(d)) =>
                     Turn(served, Tenant(c)) <= Turn(served, Tenant(d))]_vars

\* Every held call is forwarded in the end, or its client left: if no action is asked for without a break for
\* ever, by calls of which each comes before the last one ended.
NobodyWaitsForEver == \A c \in Calls : state[c] = "waiting" ~> state[c] # "waiting"
NoActionWithoutBreak ==
    \A a \in Actions : []<>(\A c \in Calls : Action(c) = a => state[c] \notin {"ready", "forwarded"})
EveryCallServed == NoActionWithoutBreak => NobodyWaitsForEver

\* While calls are held, an executor wakes.
HeldWakes == Executors > 0 => (held # <<>> ~> held = <<>> \/ awake > 1)

-----------------------------------------------------------------------------
\* What the code does not keep. Configs show how.

\* NobodyWaitsForEver: calls for an action that is forwarded already go along without waiting, and take over
\* its slot from one another. If they never stop coming, that slot is never free. Since ShareServed, only their
\* own tenant's other calls wait for it.

\* A WaitExecution after a broken connection comes on top of the call that got the slot meanwhile,
\* and so does a tenant's share.
CapAlways == [][Cardinality(charged') > Cardinality(charged) => Cardinality(charged') <= Slots * counted']_vars

\* Two calls for one action, and one comes back by its operation's name: the action takes two slots.
OneSlotPerAction == \A c, d \in charged : Action(c) = Action(d) => c = d
=============================================================================
