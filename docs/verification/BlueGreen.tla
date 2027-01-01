------------------------------ MODULE BlueGreen ------------------------------
(* A deploy of grotz with two machines (#95), before its code exists.        *)
(* docs/verification.md says what each config checks and what is left out.   *)
(*                                                                           *)
(* Each machine has one image for its whole life, so "another machine" also  *)
(* means "another image". A command has one goal, a machine that is to serve *)
(* alone, and looks at Fly before each step to find the next one (Plan). So  *)
(* a deploy, its rerun and a rollback are the same procedure with another    *)
(* goal, and nothing is lost when the command is killed between two steps.   *)
(*                                                                           *)
(* Each rule that makes this safe has a name. A config that puts the name in *)
(* Without drops the rule, and must then fail.                               *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Machines,   \* every machine there can ever be; an id is never used again
    First,      \* the one that serves at the start
    Executors,
    Commands,   \* places a command can run: a laptop, a workflow
    MaxAsks,    \* how often somebody asks for a new deploy or a rollback
    MaxFaults,  \* kills of a command, crashes, and starts by Fly of a closed machine
    Without,    \* rules left out
    None

Rules == {
    "closed",   \* green is made closed, in one call, not made and then closed
    "test",     \* green passes its self-test before it opens
    "hold",     \* while two machines can get calls, each gives a result only once its files are in R2
    "flush",    \* green opens only once the files of results given before that are in R2 too
    "durable",  \* a machine told to hold still does after a restart
    "overlap",  \* green opens before blue closes
    "reopen",   \* a machine that was told to drain is told to take calls again before it opens
    "limit",    \* a drain has a time limit
    "lease",    \* one command at a time, wherever it runs
    "byname",   \* an executor is given the machine's own name, not the app's
    "proven",   \* the last proven machine stays until another is proven
    "volumes" } \* a rerun also removes volumes that have no machine

ASSUME Without \subseteq Rules
Has(rule) == rule \notin Without

VARIABLES
    at,      \* "none", "disk" (only its volume), "up", "down", "left" (machine gone, volume not), "gone"
    open,    \* Fly sends it new calls, and starts it for them
    test,    \* "no", "pass" or "fail": its self-test, kept as Fly metadata of the machine
    mode,    \* "free", "hold" (see the rule) or "drain" (also holds, and ends its connections)
    link,    \* "none", "idle" (a client is still connected) or "call" (a call is open)
    saved,   \* the files of every result it gave are in R2
    lost,    \* a crash took files of results it gave, before they were in R2
    proven,  \* it has served alone for the day a rollback is kept for
    exec,    \* the machine whose work and image an executor was given, in one update
    job,     \* the machine whose action it runs
    goal,    \* each running command's goal, or None
    step,    \* the step it decided on and hasn't done yet
    want,    \* the goal to run again with
    asks, faults

machine == <<at, open, test, mode, link, saved, lost, proven>>
pool == <<exec, job>>
tool == <<goal, step, want>>
vars == <<at, open, test, mode, link, saved, lost, proven, exec, job, goal, step, want, asks, faults>>

Init ==
    /\ at = [m \in Machines |-> IF m = First THEN "up" ELSE "none"]
    /\ open = [m \in Machines |-> m = First]
    /\ test = [m \in Machines |-> IF m = First THEN "pass" ELSE "no"]
    /\ mode = [m \in Machines |-> "free"]
    /\ link = [m \in Machines |-> "none"]
    /\ saved = [m \in Machines |-> TRUE]
    /\ lost = [m \in Machines |-> FALSE]
    /\ proven = [m \in Machines |-> m = First]
    /\ exec = [e \in Executors |-> First]
    /\ job = [e \in Executors |-> None]
    /\ goal = [c \in Commands |-> None]
    /\ step = [c \in Commands |-> None]
    /\ want = First
    /\ asks = 0
    /\ faults = 0

There(m) == at[m] \in {"up", "down"}
Up(m) == at[m] = "up"

-----------------------------------------------------------------------------
(* The command *)

\* The next step to where g serves alone, from what Fly shows now.
Plan(g) ==
    LET others == Machines \ {g}
        unheld == {o \in others : open[o] /\ mode[o] = "free"}
        unsaved == {o \in others : There(o) /\ ~saved[o]}
        opened == {o \in others : open[o]}
        running == {o \in others : Up(o)}
        astray == {e \in Executors : exec[e] # g}
        \* A machine that never proved itself can go at once, a proven one only after g is proven.
        over == {o \in others : at[o] = "down" /\ (~proven[o] \/ proven[g] \/ ~Has("proven"))}
        loose == {o \in others : at[o] \in {"disk", "left"}}
        On(what, set) == <<what, CHOOSE x \in set : TRUE>>
    IN  IF at[g] = "none" THEN <<"volume", g>>
        ELSE IF at[g] = "disk" THEN <<"create", g>>
        ELSE IF ~There(g) THEN <<"done", g>>
        ELSE IF Has("test") /\ test[g] = "no" THEN <<"test", g>>
        ELSE IF Has("hold") /\ unheld # {} THEN On("hold", unheld)
        ELSE IF ~open[g] /\ mode[g] = (IF Has("reopen") THEN "drain" ELSE "-") THEN <<"hold", g>>
        ELSE IF ~open[g] /\ Has("hold") /\ mode[g] = "free" THEN <<"hold", g>>
        ELSE IF ~open[g] /\ Has("flush") /\ unsaved # {} THEN On("flush", unsaved)
        ELSE IF ~Has("overlap") /\ opened # {} THEN On("close", opened)
        ELSE IF ~open[g] THEN <<"open", g>>
        ELSE IF opened # {} THEN On("close", opened)
        ELSE IF running # {} THEN
            LET o == CHOOSE x \in running : TRUE
            IN  IF link[o] # "none" /\ mode[o] # "drain" THEN <<"drain", o>> ELSE <<"stop", o>>
        ELSE IF astray # {} THEN On("roll", astray)
        ELSE IF mode[g] # "free" THEN <<"free", g>>
        ELSE IF over # {} THEN On("remove", over)
        ELSE IF Has("volumes") /\ loose # {} THEN On("wipe", loose)
        ELSE <<"done", g>>

\* One lease covers every machine of the app. It runs out by itself when the command that had it is dead.
MayStart(c) ==
    /\ goal[c] = None
    /\ Has("lease") => \A d \in Commands : goal[d] = None

\* Somebody wants a new machine, or an old one that is still there: a rollback.
Ask(c, g) ==
    /\ MayStart(c)
    /\ asks < MaxAsks
    /\ at[g] = "none" \/ (There(g) /\ test[g] = "pass")
    /\ g # want
    /\ asks' = asks + 1
    /\ goal' = [goal EXCEPT ![c] = g]
    /\ want' = g
    /\ UNCHANGED <<machine, pool, step, faults>>

\* The same command again: by hand after it was killed, or by the daily clean-up.
Rerun(c) ==
    /\ MayStart(c)
    /\ Plan(want)[1] # "done"
    /\ goal' = [goal EXCEPT ![c] = want]
    /\ UNCHANGED <<machine, pool, step, want, asks, faults>>

Look(c) ==
    /\ goal[c] # None
    /\ step[c] = None
    /\ IF test[goal[c]] = "fail"
         \* A clean rollback: on with the machine that serves.
         THEN \E o \in Machines \ {goal[c]} :
                /\ open[o] /\ test[o] = "pass"
                /\ goal' = [goal EXCEPT ![c] = o]
                /\ want' = o
                /\ UNCHANGED step
         ELSE /\ IF Plan(goal[c])[1] = "done"
                   THEN goal' = [goal EXCEPT ![c] = None] /\ UNCHANGED step
                   ELSE step' = [step EXCEPT ![c] = Plan(goal[c])] /\ UNCHANGED goal
              /\ UNCHANGED want
    /\ UNCHANGED <<machine, pool, asks, faults>>

\* What a stop, a crash or a sleep leaves of the mode.
Rested(m) ==
    IF ~Has("durable") THEN "free" ELSE IF mode[m] = "drain" /\ Has("reopen") THEN "hold" ELSE mode[m]

\* Each step is one call to Fly or to the machine. Since the command looked, the machine may have changed.
\* "test", "hold" and "free" start a machine that sleeps.
Do(c) ==
    LET what == step[c][1]
        x == step[c][2]
        Only(rest) == UNCHANGED rest
    IN
    /\ step[c] # None
    /\ step' = [step EXCEPT ![c] = None]
    /\ UNCHANGED <<goal, want, asks, faults>>
    /\ CASE what = "volume" ->
              /\ at' = IF at[x] = "none" THEN [at EXCEPT ![x] = "disk"] ELSE at
              /\ Only(<<open, test, mode, link, saved, lost, proven, pool>>)
         [] what = "create" ->
              /\ at' = IF at[x] = "disk" THEN [at EXCEPT ![x] = "up"] ELSE at
              /\ open' = IF at[x] = "disk" /\ ~Has("closed") THEN [open EXCEPT ![x] = TRUE] ELSE open
              /\ mode' = IF at[x] = "disk" /\ Has("hold") THEN [mode EXCEPT ![x] = "hold"] ELSE mode
              /\ Only(<<test, link, saved, lost, proven, pool>>)
         [] what = "test" ->
              /\ IF There(x)
                   THEN /\ at' = [at EXCEPT ![x] = "up"]
                        /\ \E r \in {"pass", "fail"} : test' = [test EXCEPT ![x] = r]
                   ELSE UNCHANGED <<at, test>>
              /\ Only(<<open, mode, link, saved, lost, proven, pool>>)
         [] what \in {"hold", "free"} ->
              /\ IF There(x)
                   THEN at' = [at EXCEPT ![x] = "up"] /\ mode' = [mode EXCEPT ![x] = what]
                   ELSE UNCHANGED <<at, mode>>
              /\ Only(<<open, test, link, saved, lost, proven, pool>>)
         [] what = "flush" ->  \* waits
              /\ saved[x]
              /\ Only(<<machine, pool>>)
         [] what = "open" ->
              /\ open' = [open EXCEPT ![x] = There(x)]
              /\ Only(<<at, test, mode, link, saved, lost, proven, pool>>)
         [] what = "close" ->
              /\ open' = [open EXCEPT ![x] = FALSE]
              /\ Only(<<at, test, mode, link, saved, lost, proven, pool>>)
         [] what = "drain" ->
              /\ mode' = IF Up(x) THEN [mode EXCEPT ![x] = "drain"] ELSE mode
              /\ link' = IF link[x] = "idle" THEN [link EXCEPT ![x] = "none"] ELSE link
              /\ Only(<<at, open, test, saved, lost, proven, pool>>)
         [] what = "stop" ->  \* waits for the open calls, or for the time limit, and for the uploads
              /\ ~Up(x) \/ (saved[x] /\ (link[x] # "call" \/ Has("limit")))
              /\ at' = IF Up(x) THEN [at EXCEPT ![x] = "down"] ELSE at
              /\ link' = [link EXCEPT ![x] = "none"]
              /\ mode' = IF Up(x) THEN [mode EXCEPT ![x] = Rested(x)] ELSE mode
              /\ Only(<<open, test, saved, lost, proven, pool>>)
         [] what = "roll" ->  \* an action it still had goes back to its machine's queue
              /\ exec' = [exec EXCEPT ![x] = goal[c]]
              /\ job' = [job EXCEPT ![x] = None]
              /\ Only(<<machine>>)
         [] what = "remove" ->  \* Fly refuses to remove a running machine
              /\ at' = IF at[x] = "down" THEN [at EXCEPT ![x] = "left"] ELSE at
              /\ open' = IF at[x] = "down" THEN [open EXCEPT ![x] = FALSE] ELSE open
              /\ Only(<<test, mode, link, saved, lost, proven, pool>>)
         [] what = "wipe" ->
              /\ at' = IF at[x] \in {"disk", "left"} THEN [at EXCEPT ![x] = "gone"] ELSE at
              /\ Only(<<open, test, mode, link, saved, lost, proven, pool>>)

-----------------------------------------------------------------------------
(* Everything else that happens *)

\* Fly sends new calls to an open machine, and wakes it. A client that is connected sends its next call
\* to the same machine, closed or not, until that ends the connection.
NewCall(m) ==
    /\ link[m] # "call"
    /\ mode[m] # "drain"
    /\ (There(m) /\ open[m]) \/ (Up(m) /\ link[m] = "idle")
    /\ at' = [at EXCEPT ![m] = "up"]
    /\ link' = [link EXCEPT ![m] = "call"]
    /\ UNCHANGED <<open, test, mode, saved, lost, proven, pool, tool, asks, faults>>

\* A call ends with a result. Unless the machine holds results back, its files may not be in R2 yet.
EndCall(m) ==
    /\ link[m] = "call"
    /\ link' = [link EXCEPT ![m] = IF mode[m] = "drain" THEN "none" ELSE "idle"]
    /\ saved' = IF mode[m] = "free" THEN [saved EXCEPT ![m] = FALSE] ELSE saved
    /\ UNCHANGED <<at, open, test, mode, lost, proven, pool, tool, asks, faults>>

Save(m) ==
    /\ Up(m) /\ ~saved[m]
    /\ saved' = [saved EXCEPT ![m] = TRUE]
    /\ UNCHANGED <<at, open, test, mode, link, lost, proven, pool, tool, asks, faults>>

\* A machine without calls stops itself, in order: what it has goes to R2 first.
Sleep(m) ==
    /\ Up(m) /\ link[m] # "call" /\ saved[m]
    /\ at' = [at EXCEPT ![m] = "down"]
    /\ link' = [link EXCEPT ![m] = "none"]
    /\ mode' = [mode EXCEPT ![m] = Rested(m)]
    /\ UNCHANGED <<open, test, saved, lost, proven, pool, tool, asks, faults>>

\* A crash loses its calls and what wasn't in R2, as today. The next start is NewCall's, or Fly's.
Crash(m) ==
    /\ Up(m)
    /\ faults < MaxFaults
    /\ faults' = faults + 1
    /\ at' = [at EXCEPT ![m] = "down"]
    /\ link' = [link EXCEPT ![m] = "none"]
    /\ mode' = [mode EXCEPT ![m] = Rested(m)]
    /\ saved' = [saved EXCEPT ![m] = TRUE]  \* nothing is left that could be waited for
    /\ lost' = [lost EXCEPT ![m] = @ \/ ~saved[m]]
    /\ UNCHANGED <<open, test, proven, pool, tool, asks>>

\* Fly starts a machine that is stopped and closed: its restart policy, or a host that comes back.
Wake(m) ==
    /\ at[m] = "down" /\ ~open[m]
    /\ faults < MaxFaults
    /\ faults' = faults + 1
    /\ at' = [at EXCEPT ![m] = "up"]
    /\ UNCHANGED <<open, test, mode, link, saved, lost, proven, pool, tool, asks>>

Kill(c) ==
    /\ goal[c] # None
    /\ faults < MaxFaults
    /\ faults' = faults + 1
    /\ goal' = [goal EXCEPT ![c] = None]
    /\ step' = [step EXCEPT ![c] = None]
    /\ UNCHANGED <<machine, pool, want, asks>>

\* An executor takes an action from the machine it was given. The app's name is every running machine.
Take(e) ==
    /\ job[e] = None
    /\ \E m \in IF Has("byname") THEN {exec[e]} ELSE Machines :
         /\ Up(m) /\ link[m] = "call"
         /\ job' = [job EXCEPT ![e] = m]
    /\ UNCHANGED <<machine, exec, tool, asks, faults>>

Finish(e) ==
    /\ job[e] # None
    /\ job' = [job EXCEPT ![e] = None]
    /\ UNCHANGED <<machine, exec, tool, asks, faults>>

Prove(m) ==
    /\ open[m] /\ test[m] = "pass" /\ ~proven[m]
    /\ \A o \in Machines \ {m} : ~open[o]
    /\ proven' = [proven EXCEPT ![m] = TRUE]
    /\ UNCHANGED <<at, open, test, mode, link, saved, lost, pool, tool, asks, faults>>

Next ==
    \/ \E c \in Commands : Look(c) \/ Do(c) \/ Rerun(c) \/ Kill(c) \/ \E g \in Machines : Ask(c, g)
    \/ \E m \in Machines : NewCall(m) \/ EndCall(m) \/ Save(m) \/ Sleep(m) \/ Crash(m) \/ Wake(m) \/ Prove(m)
    \/ \E e \in Executors : Take(e) \/ Finish(e)

Spec == Init /\ [][Next]_vars

\* A command goes on, one that was killed is run again, uploads end, and a closed machine goes to sleep.
\* Nothing says that a call ever ends.
LiveSpec ==
    /\ Spec
    /\ WF_vars(\E c \in Commands : Rerun(c))
    /\ \A c \in Commands : WF_vars(Look(c)) /\ WF_vars(Do(c))
    /\ \A m \in Machines : WF_vars(Save(m)) /\ WF_vars(~open[m] /\ Sleep(m))

-----------------------------------------------------------------------------
(* Claims *)

\* No traffic to a machine that failed its test or never took it.
OnlyTestedServe == \A m \in Machines : open[m] \/ link[m] # "none" => test[m] = "pass"

\* There is always a machine that takes new calls (asleep counts: a call wakes it).
SomebodyServes == \E m \in Machines : There(m) /\ open[m] /\ mode[m] # "drain"

\* A build whose next call goes to another machine finds the files of every result it was given, but for
\* those that a crash took. Those are on no machine: without a deploy they would be gone too.
FilesFollow == \A m, o \in Machines : m # o /\ ~saved[m] => ~open[o]

\* And a crash takes files of a result only while its machine is the only open one, as it would without a
\* deploy. Once two are open, no result is given whose files could be lost.
LostAlone ==
    [][\A m \in Machines : lost'[m] /\ ~lost[m] => \A o \in Machines \ {m} : ~open[o]]_vars

\* Not kept, and no rule can: without the exception for a crash.
EveryFileFollows == \A m, o \in Machines : m # o /\ (~saved[m] \/ lost[m]) => ~open[o]

\* An executor runs actions of the machine that has its image, and of no other.
OneImage == \A e \in Executors : job[e] \in {None, exec[e]}

\* A machine is removed only when it is closed and has no call, and a proven one stays to go back to.
RemovedSafely ==
    [][\A m \in Machines : There(m) /\ at'[m] \notin {"up", "down"} =>
          /\ ~open[m] /\ link[m] = "none"
          /\ proven[m] => \E o \in Machines \ {m} : There(o) /\ proven[o]]_vars

\* One machine serves, every executor is its, and nothing is left over but stopped, proven machines.
Settled ==
    \E g \in Machines :
        /\ There(g) /\ open[g] /\ test[g] = "pass" /\ mode[g] = "free"
        /\ \A o \in Machines \ {g} : ~open[o] /\ (at[o] \in {"none", "gone"} \/ (at[o] = "down" /\ proven[o]))
        /\ \A e \in Executors : exec[e] = g

Ends == <>[]Settled
=============================================================================
