----------------------------- MODULE R2Results -----------------------------
(***************************************************************************)
(* An action's result in the R2 bucket (#94): proxy/store_results.go and   *)
(* proxy/results_r2.go. R2Tier.tla has the files. docs/verification.md     *)
(* says what is claimed and what is left out.                              *)
(*                                                                         *)
(* One action, whose result names Files, those in its directories too. It  *)
(* runs, its files are copied to the bucket, and its result waits for them *)
(* to be there. The machine can lose its disk at any time. A build asks    *)
(* for the result, and then reads the files, for up to a day.              *)
(*                                                                         *)
(* The bucket deletes what is Days old. Nobody reads that rule: what the   *)
(* code knows of a file is the day on which it was copied (the journal).   *)
(*                                                                         *)
(* WaitsForFiles, UsesOldestDay and ChecksFiles are the guards. A config   *)
(* with one of them FALSE shows what it is for.                            *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Files,
    Days,           \* the age at which the bucket deletes an object
    LastDay,
    WaitsForFiles,  \* a result goes to the bucket only once the journal has every file
    UsesOldestDay,  \* it counts from the day of its oldest file, not from its own
    ChecksFiles,    \* Buildfarm gives a result out only if it finds every file (ensureOutputsPresent)
    CanBeEmptied    \* somebody deletes files in the bucket by hand

VARIABLES
    today,
    disk,       \* the files on the machine's disk
    object,     \* the day on which the bucket got each file, or None
    journal,    \* the day on which a file was copied, as far as the store remembers, or None
    waiting,    \* the result waits for its files
    result,     \* the bucket's result: the day written in it, and the day on which it was stored, or None
    build       \* None while it has no result, or the days since it got one from the bucket

vars == <<today, disk, object, journal, waiting, result, build>>

None == 100
Nothing == [f \in Files |-> None]
NoResult == [counts |-> None, stored |-> None]
Dates == 0..LastDay \cup {None}

TypeOK ==
    /\ today \in 0..LastDay /\ disk \subseteq Files
    /\ object \in [Files -> Dates] /\ journal \in [Files -> Dates]
    /\ waiting \in BOOLEAN
    /\ result \in [counts : Dates, stored : Dates]
    /\ build \in {None, 0, 1}

Init ==
    /\ today = 0 /\ disk = {} /\ object = Nothing /\ journal = Nothing
    /\ waiting = FALSE /\ result = NoResult /\ build = None

\* What has a day counts as there until its last day (store.go: head; store_results.go: freshDay).
Fresh(day) == day # None /\ today < day + Days - 1

\* journal.has: after half the time the file is copied again, and isn't good for a new result.
Known(f) == journal[f] # None /\ today < journal[f] + (Days + 1) \div 2

InBucket(f) == object[f] # None

\* The action runs, and the worker has its files.
Run ==
    /\ build = None
    /\ disk' = Files /\ waiting' = TRUE
    /\ UNCHANGED <<today, object, journal, result, build>>

Copy(f) ==
    /\ f \in disk /\ ~Known(f)
    /\ object' = [object EXCEPT ![f] = today]
    /\ journal' = [journal EXCEPT ![f] = today]
    /\ UNCHANGED <<today, disk, waiting, result, build>>

Oldest == CHOOSE day \in {journal[f] : f \in Files} : \A f \in Files : day <= journal[f]

Store ==
    /\ waiting
    /\ WaitsForFiles => \A f \in Files : Known(f)
    /\ result' = [counts |-> IF UsesOldestDay /\ WaitsForFiles THEN Oldest ELSE today, stored |-> today]
    /\ waiting' = FALSE
    /\ UNCHANGED <<today, disk, object, journal, build>>

\* What was waiting is given up: the process ended, or a file was evicted before it was copied.
GiveUp ==
    /\ waiting /\ waiting' = FALSE
    /\ UNCHANGED <<today, disk, object, journal, result, build>>

Evict(f) ==
    /\ f \in disk /\ disk' = disk \ {f}
    /\ UNCHANGED <<today, object, journal, waiting, result, build>>

\* A crash empties the cache and keeps the journal. A new machine has neither.
Crash ==
    /\ disk' = {} /\ waiting' = FALSE
    /\ journal' \in {journal, Nothing}
    /\ UNCHANGED <<today, object, result, build>>

\* The build gets the result from the bucket.
Serve ==
    /\ build = None /\ Fresh(result.counts)
    /\ ChecksFiles => \A f \in Files : f \in disk \/ Fresh(object[f])
    /\ build' = 0
    /\ UNCHANGED <<today, disk, object, journal, waiting, result>>

Finish ==
    /\ build # None /\ build' = None
    /\ UNCHANGED <<today, disk, object, journal, waiting, result>>

\* TIME: no build needs a file for longer than until the end of the next day. The margin is a day.
NextDay ==
    /\ today < LastDay /\ build # 1
    /\ today' = today + 1
    /\ object' = [f \in Files |-> IF InBucket(f) /\ today' >= object[f] + Days THEN None ELSE object[f]]
    /\ result' = IF result.stored # None /\ today' >= result.stored + Days THEN NoResult ELSE result
    /\ build' = IF build = None THEN None ELSE build + 1
    /\ UNCHANGED <<disk, journal, waiting>>

Empty(f) ==
    /\ CanBeEmptied /\ InBucket(f)
    /\ object' = [object EXCEPT ![f] = None]
    /\ UNCHANGED <<today, disk, journal, waiting, result, build>>

Next ==
    \/ Run \/ Store \/ GiveUp \/ Crash \/ Serve \/ Finish \/ NextDay
    \/ \E f \in Files : Copy(f) \/ Evict(f) \/ Empty(f)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* A result that is served has its files, in the bucket, until the build has read them: whatever happens to
\* the disk.
ServedHasFiles == build # None => \A f \in Files : InBucket(f)

\* The same of any result that a build could get, so no lookup brings back what is worth nothing.
KeptHasFiles == Fresh(result.counts) => \A f \in Files : InBucket(f)

\* What Buildfarm's look at the files is for: at the moment when a result is served, they are somewhere,
\* even if somebody has deleted some from the bucket.
CheckedWhenServed ==
    [][build = None /\ build' # None => \A f \in Files : f \in disk \/ InBucket(f)]_vars
=============================================================================
