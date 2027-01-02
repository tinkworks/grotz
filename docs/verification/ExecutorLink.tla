---------------------------- MODULE ExecutorLink ----------------------------
(* How an executor and the main machine agree on their image (#136, #137):   *)
(* the greeting on each connection of the private link (proxy/private.go,    *)
(* proxy/forward.go), wake requests and their 409 (proxy/scale.go), and the  *)
(* executor's stop (start-executor.sh). The main machine is replaced in      *)
(* place, and the executors are deployed after it.                           *)
(* docs/verification.md says what each config checks and what is left out.   *)
(*                                                                           *)
(* Time isn't modeled: whatever has a time limit may reach it at any moment. *)
(*                                                                           *)
(* Each rule that makes this work has a name. A config that puts the name in *)
(* Without drops the rule, and must then fail.                               *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Executors,
    Images,      \* <<compiler, whether it has the greeting>>: see below
    First,       \* the image of all machines at the start
    MaxChanges,  \* how often the main machine is replaced, or restarts while somebody builds
    Without      \* rules left out

\* /etc/image-id names the compiler but not the proxy, so two images can differ in the greeting alone.
Old == <<"a", FALSE>>
New == <<"a", TRUE>>
NewNext == <<"b", TRUE>>
OldNext == <<"b", FALSE>>
ThreeImages == {Old, New, NewNext}   \* from before the greeting to after it, and on, and back
TwoImages == {New, NewNext}
BothOld == {Old, OldNext}

Rules == {
    "valkey",      \* the greeting is on Valkey's port, where actions are taken and results reported
    "files",       \* and on that of the worker's files
    "oneprocess",  \* the process that answers a greeting passes on that connection, so both end together
    "checkfirst",  \* nothing is passed on before the greeting was checked
    "retry",       \* no answer is a main machine that restarts, and not another image
    "conflict",    \* a wake request from a main machine with another image is refused, and stops the executor
    "linkid",      \* a wake request names the greeting too, and not only the compiler
    "expires",     \* an executor that refused is asked again after a while
    "startends" }  \* a worker that doesn't reach Valkey as it starts ends, by itself or by start-executor.sh

ASSUME Without \subseteq Rules
ASSUME First \in Images
Has(rule) == rule \notin Without

Ports == {"valkey", "files"}
Compiler(i) == i[1]

VARIABLES
    main,     \* the main machine's image
    port,     \* each port there: "closed", "silent" (open, but nothing reads yet) or "answers"
    queued,   \* an action waits for an executor
    files,    \* the compilers whose outputs are among the main machine's files
    results,  \* the compilers whose results it serves
    ask,      \* of each executor, in `proxy wake`: "quiet", "asking" or "refused" (not asked for 5 minutes)
    changes,
    on,       \* each executor's image
    state,    \* "asleep", "starting" (its worker), "awake", "stopping", or "leaving" (stopping as the main
              \* machine has another image)
    link,     \* its connection to each port, see Links
    job,      \* what its worker has in hand, see Jobs
    met       \* since it started, the main machine had another image than it

mainVars == <<main, port, files, results, changes>>
execVars == <<on, state, link, job, met>>
vars == <<main, port, queued, files, results, ask, changes, on, state, link, job, met>>

Links == {
    "none",
    "asked",   \* the executor has sent its greeting
    "raw",     \* it has sent its worker's first bytes, without a greeting
    "same",    \* the main machine has answered "same", and passes on from here
    "diff",    \* it has answered anything else
    "held",    \* refused, and kept open in silence
    "open" }

\* None, or whose action it runs and whether the files of its outputs are at the main machine.
None == <<>>
Jobs == {None} \cup {<<Compiler(i), sent>> : i \in Images, sent \in BOOLEAN}

NoLink == [p \in Ports |-> "none"]
Running(e) == state[e] # "asleep"
Serving == \E p \in Ports : port[p] = "answers"

TypeOK ==
    /\ main \in Images /\ on \in [Executors -> Images]
    /\ port \in [Ports -> {"closed", "silent", "answers"}]
    /\ queued \in BOOLEAN
    /\ files \subseteq {Compiler(i) : i \in Images} /\ results \subseteq {Compiler(i) : i \in Images}
    /\ ask \in [Executors -> {"quiet", "asking", "refused"}]
    /\ changes \in 0..MaxChanges
    /\ state \in [Executors -> {"asleep", "starting", "awake", "stopping", "leaving"}]
    /\ link \in [Executors -> [Ports -> Links]]
    /\ job \in [Executors -> Jobs]
    /\ met \in [Executors -> BOOLEAN]

Init ==
    /\ main = First /\ port = [p \in Ports |-> "closed"] /\ queued = FALSE
    /\ files = {} /\ results = {}
    /\ ask = [e \in Executors |-> "quiet"]
    /\ changes = 0
    /\ on = [e \in Executors |-> First]
    /\ state = [e \in Executors |-> "asleep"]
    /\ link = [e \in Executors |-> NoLink]
    /\ job = [e \in Executors |-> None]
    /\ met = [e \in Executors |-> FALSE]

-----------------------------------------------------------------------------
(* The main machine *)

\* Its connections end. An answer "diff" that is on its way still arrives. So would "same", but then the
\* connection is at its end, unless another process is to pass on.
Cut(l) == IF l = "diff" \/ (l = "same" /\ ~Has("oneprocess")) THEN l ELSE "none"

\* It is down, and comes back with image i.
Down(i) ==
    /\ main' = i
    /\ port' = [p \in Ports |-> "closed"]
    /\ ask' = [e \in Executors |-> "quiet"]
    /\ link' = [e \in Executors |-> [p \in Ports |-> Cut(link[e][p])]]
    /\ met' = [e \in Executors |-> met[e] \/ (Running(e) /\ on[e] # i)]

\* It is replaced in place, or restarts or crashes with the same image, at any moment. start.sh empties the cache
\* of another compiler. A build that waited calls again.
Change(i) ==
    /\ changes < MaxChanges
    /\ changes' = changes + 1
    /\ Down(i)
    /\ files' = IF Compiler(i) = Compiler(main) THEN files ELSE {}
    /\ results' = IF Compiler(i) = Compiler(main) THEN results ELSE {}
    /\ UNCHANGED <<queued, on, state, job>>

\* Nobody builds: it stops until the next call.
MainSleeps ==
    /\ ~queued /\ Serving
    /\ Down(main)
    /\ UNCHANGED <<queued, files, results, changes, on, state, job>>

\* `proxy listen` opens the ports one by one, and much later `proxy serve` begins to read them, one by one.
Open(p) ==
    /\ port[p] = "closed"
    /\ port' = [port EXCEPT ![p] = "silent"]
    /\ UNCHANGED <<main, queued, files, results, ask, changes, execVars>>

Serve(p) ==
    /\ port[p] = "silent" /\ \A q \in Ports : port[q] # "closed"
    /\ port' = [port EXCEPT ![p] = "answers"]
    /\ UNCHANGED <<main, queued, files, results, ask, changes, execVars>>

Build ==
    /\ ~queued
    /\ queued' = TRUE
    /\ UNCHANGED <<mainVars, ask, execVars>>

Greets(i, p) == i[2] /\ Has(p)

\* The main machine reads the first bytes of a connection, and passes them on or answers (forwardPrivate). One
\* from before the greeting passes on all, and Valkey answers a greeting with an error.
Read(e, p) ==
    /\ port[p] = "answers"
    /\ link[e][p] \in {"asked", "raw"}
    /\ link' = [link EXCEPT ![e][p] =
           IF link[e][p] = "raw" THEN IF Greets(main, p) THEN "held" ELSE "open"
           ELSE IF main = on[e] THEN "same" ELSE "diff"]
    /\ UNCHANGED <<mainVars, queued, ask, on, state, job, met>>

-----------------------------------------------------------------------------
(* Wake requests: proxy wake, Fly's proxy, and proxy awake *)

Ask(e) ==
    /\ queued /\ Serving
    /\ ask[e] = "quiet"
    /\ ask' = [ask EXCEPT ![e] = "asking"]
    /\ UNCHANGED <<mainVars, queued, execVars>>

\* Nothing queues any more, so it isn't asked again.
AskNoMore(e) ==
    /\ ~queued /\ ask[e] = "asking"
    /\ ask' = [ask EXCEPT ![e] = "quiet"]
    /\ UNCHANGED <<mainVars, queued, execVars>>

Begin(e) ==
    /\ state[e] = "asleep"
    /\ state' = [state EXCEPT ![e] = "starting"]
    /\ met' = [met EXCEPT ![e] = on[e] # main]
    /\ UNCHANGED <<mainVars, queued, ask, on, link, job>>

\* A request starts a machine that is stopped.
Wake(e) == ask[e] = "asking" /\ Begin(e)

\* So does any other connection to it, from the private network, or somebody by hand.
Stray(e) == ask[e] # "asking" /\ Begin(e)

Accepts(e) ==
    \/ main = on[e]
    \/ ~Has("conflict")
    \/ ~Has("linkid") /\ Compiler(main) = Compiler(on[e])

\* The executor answers, from before its worker starts until it stops. Until then the request is tried again.
Answer(e) ==
    /\ ask[e] = "asking" /\ state[e] \in {"starting", "awake"}
    /\ IF Accepts(e)
         THEN ask' = [ask EXCEPT ![e] = "quiet"] /\ UNCHANGED state
         ELSE /\ ask' = [ask EXCEPT ![e] = "refused"]
              /\ state' = [state EXCEPT ![e] = "leaving"]
    /\ UNCHANGED <<mainVars, queued, on, link, job, met>>

\* The 5 minutes are over.
Expire(e) ==
    /\ ask[e] = "refused" /\ Has("expires")
    /\ ask' = [ask EXCEPT ![e] = "quiet"]
    /\ UNCHANGED <<mainVars, queued, execVars>>

-----------------------------------------------------------------------------
(* The executor *)

\* proxy forward connects for the worker, and before that for the look of start-executor.sh whether it listens.
Connect(e, p) ==
    /\ Running(e) /\ link[e][p] = "none" /\ port[p] # "closed"
    /\ link' = [link EXCEPT ![e][p] = IF Greets(on[e], p) THEN "asked" ELSE "raw"]
    /\ UNCHANGED <<mainVars, queued, ask, on, state, job, met>>

\* It waited long enough (greetWait, refusedWait, or the worker's own limit), and connects again.
GiveUp(e, p) ==
    /\ link[e][p] \in {"asked", "raw", "same", "held"}
    /\ link' = [link EXCEPT ![e][p] = "none"]
    /\ state' = IF link[e][p] = "asked" /\ ~Has("retry") THEN [state EXCEPT ![e] = "leaving"] ELSE state
    /\ UNCHANGED <<mainVars, queued, ask, on, job, met>>

\* It reads the answer (greet). Another image ends proxy forward, which has start-executor.sh stop all.
Hear(e, p) ==
    /\ \/ link[e][p] = "diff"
       \/ link[e][p] = "same" /\ port[p] # "closed"
    /\ link' = [link EXCEPT ![e][p] = IF @ = "same" THEN "open" ELSE "none"]
    /\ state' = IF link[e][p] = "diff" THEN [state EXCEPT ![e] = "leaving"] ELSE state
    /\ UNCHANGED <<mainVars, queued, ask, on, job, met>>

\* What the worker sends on its connection reaches the service.
Passes(e, p) ==
    \/ link[e][p] = "open" /\ port[p] = "answers"
    \/ ~Has("checkfirst") /\ link[e][p] = "asked" /\ port[p] = "answers"

\* The worker has registered, and its metrics can be read.
Ready(e) ==
    /\ state[e] = "starting" /\ Passes(e, "valkey")
    /\ state' = [state EXCEPT ![e] = "awake"]
    /\ UNCHANGED <<mainVars, queued, ask, on, link, job, met>>

\* The main machine will pass on what comes from this executor.
LetsIn(e, p) == main = on[e] \/ (~Greets(main, p) /\ ~Greets(on[e], p))

\* The worker didn't reach Valkey in time and ends, and the machine with it. A main machine that lets it in does so
\* in time, once it answers at all.
StartFails(e) ==
    /\ state[e] = "starting" /\ Has("startends")
    /\ port["valkey"] # "answers" \/ ~LetsIn(e, "valkey")
    /\ state' = [state EXCEPT ![e] = "stopping"]
    /\ UNCHANGED <<mainVars, queued, ask, on, link, job, met>>

Take(e) ==
    /\ state[e] = "awake" /\ job[e] = None
    /\ queued /\ Passes(e, "valkey")
    /\ queued' = FALSE
    /\ job' = [job EXCEPT ![e] = <<Compiler(main), FALSE>>]
    /\ UNCHANGED <<mainVars, ask, on, state, link, met>>

\* The action has run. Its outputs go to the main machine first, and then its result. An executor that stops
\* still finishes what it has in hand.
Upload(e) ==
    /\ job[e] # None /\ ~job[e][2] /\ Passes(e, "files")
    /\ files' = files \cup {Compiler(on[e])}
    /\ job' = [job EXCEPT ![e] = <<@[1], TRUE>>]
    /\ UNCHANGED <<main, port, queued, results, ask, changes, on, state, link, met>>

Report(e) ==
    /\ job[e] # None /\ job[e][2] /\ Passes(e, "valkey")
    /\ results' = results \cup {Compiler(on[e])}
    /\ job' = [job EXCEPT ![e] = None]
    /\ UNCHANGED <<main, port, queued, files, ask, changes, on, state, link, met>>

\* The worker gives up an action whose outputs or result it can't write.
Fail(e) ==
    /\ job[e] # None
    /\ job' = [job EXCEPT ![e] = None]
    /\ UNCHANGED <<mainVars, queued, ask, on, state, link, met>>

\* Nothing in hand and no wake request for a while. While a worker starts, its metrics can't be read, and that
\* counts as having something in hand.
Idle(e) ==
    /\ state[e] = "awake" /\ job[e] = None
    /\ state' = [state EXCEPT ![e] = "stopping"]
    /\ UNCHANGED <<mainVars, queued, ask, on, link, job, met>>

\* The main machine still asks it to stay, each time before the while is over.
Kept(e) == queued /\ Serving /\ Accepts(e)

\* All has ended, or was killed after 100 s.
Stopped(e) ==
    /\ state[e] \in {"stopping", "leaving"}
    /\ state' = [state EXCEPT ![e] = "asleep"]
    /\ link' = [link EXCEPT ![e] = NoLink]
    /\ job' = [job EXCEPT ![e] = None]
    /\ met' = [met EXCEPT ![e] = FALSE]
    /\ UNCHANGED <<mainVars, queued, ask, on>>

\* It is deployed on the main machine's image, one executor after another: at any moment with `now`. Fly leaves
\* the machine stopped or starts it. The main machine doesn't hear of it.
Deploy(e) ==
    /\ on[e] # main
    /\ on' = [on EXCEPT ![e] = main]
    /\ \E s \in {"asleep", "starting"} : state' = [state EXCEPT ![e] = s]
    /\ link' = [link EXCEPT ![e] = NoLink]
    /\ job' = [job EXCEPT ![e] = None]
    /\ met' = [met EXCEPT ![e] = FALSE]
    /\ UNCHANGED <<mainVars, queued, ask>>

-----------------------------------------------------------------------------

Next ==
    \/ \E i \in Images : Change(i)
    \/ MainSleeps \/ Build
    \/ \E p \in Ports : Open(p) \/ Serve(p)
    \/ \E e \in Executors :
        \/ Ask(e) \/ AskNoMore(e) \/ Wake(e) \/ Stray(e) \/ Answer(e) \/ Expire(e)
        \/ Ready(e) \/ StartFails(e) \/ Take(e) \/ Upload(e) \/ Report(e) \/ Fail(e)
        \/ Idle(e) \/ Stopped(e) \/ Deploy(e)
        \/ \E p \in Ports : Connect(e, p) \/ Read(e, p) \/ GiveUp(e, p) \/ Hear(e, p)

Spec == Init /\ [][Next]_vars

\* The main machine starts while somebody builds, and not otherwise. The deploy waits until an executor sleeps
\* (without `now`). A step that a time limit can cut off again and again comes through in the end (SF).
LiveSpec ==
    /\ Spec
    /\ \A p \in Ports : WF_vars(queued /\ Open(p)) /\ WF_vars(queued /\ Serve(p))
    /\ \A e \in Executors :
        /\ WF_vars(Ask(e)) /\ WF_vars(Expire(e)) /\ SF_vars(Wake(e)) /\ SF_vars(Answer(e))
        /\ SF_vars(Ready(e)) /\ SF_vars(StartFails(e)) /\ SF_vars(Take(e)) /\ WF_vars(Fail(e))
        /\ WF_vars(~Kept(e) /\ Idle(e)) /\ WF_vars(Stopped(e))
        /\ SF_vars(state[e] = "asleep" /\ Deploy(e))
        /\ \A p \in Ports : SF_vars(Connect(e, p)) /\ SF_vars(Read(e, p)) /\ SF_vars(Hear(e, p))

-----------------------------------------------------------------------------
(* Claims *)

\* An executor runs actions only of a main machine with its compiler.
OneImage == \A e \in Executors : job[e] # None => job[e][1] = Compiler(on[e])

\* The main machine serves only results of its own compiler, also of an action that was in hand as it changed.
OwnResults == results \subseteq {Compiler(main)}

\* More than that needs: not even a file comes from another compiler. Files are named by their contents.
OwnFiles == files \subseteq {Compiler(main)}

\* An executor stops as one with another image only if the main machine had another one since it started. So a
\* plain restart never does that.
NotBlamed == \A e \in Executors : state[e] = "leaving" => met[e]

\* Work that waits for an executor gets one.
WorkServed == queued ~> ~queued

\* An executor that the main machine lets do nothing doesn't stay awake.
UselessStops == \A e \in Executors : on[e] # main ~> (state[e] = "asleep" \/ on[e] = main)

\* Nor does one whose worker can't start.
StartEnds == \A e \in Executors : state[e] = "starting" ~> state[e] # "starting"

\* The deploy comes to its end.
AllDeployed == <>[](\A e \in Executors : on[e] = main)
=============================================================================
