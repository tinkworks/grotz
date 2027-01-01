------------------------------- MODULE R2Tier -------------------------------
(***************************************************************************)
(* The second tier of the cache (#67): Buildfarm's cache on disk, the      *)
(* uploader that copies its files to an R2 bucket in the background, and   *)
(* the delegate that Buildfarm asks for what its disk doesn't have         *)
(* (proxy/store.go, proxy/delegate.go). docs/verification.md says what is  *)
(* claimed and what is left out.                                           *)
(*                                                                         *)
(* One client, as Bazel does it: it asks for each input whether it is      *)
(* there, uploads those that are missing, and has the action run, which    *)
(* reads every input. An input that can't be read fails the action, and    *)
(* the client asks for all of them again. The client has the files itself. *)
(*                                                                         *)
(* Time isn't modeled. Two limits in the code stand on time, and are told  *)
(* here as conditions, marked TIME.                                        *)
(*                                                                         *)
(* Each constant but Blobs, QueueSize and MaxLosses is a guard of the      *)
(* design. A config with one of them FALSE shows what it is for.           *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Blobs,
    QueueSize,          \* files that can wait for the uploader
    MaxLosses,          \* how often the disk loses files the build needs: it can't for ever, or no build ends
    AsksFirst,          \* "present" only for a blob that a HEAD or a PUT has just found in the bucket
    LeavesMargin,       \* an object that the bucket will soon expire is "missing"
    ChecksHash,         \* what comes from the bucket is hashed before it counts as read
    DropsWhenFull,      \* a full queue drops a file; otherwise the upload waits for room
    LimitsWaits,        \* a HEAD that isn't answered in time is "missing"; otherwise it is waited for
    RemembersFailures,  \* a blob that couldn't be read is "missing" for a while, whatever a HEAD says
    RemembersUnasked,   \* that holds too for a read that the open breaker ended before the bucket was asked
    KeepsObjects        \* a reader never deletes an object, a corrupt one neither: the next copy replaces it.
                        \* Otherwise a second reader, whose deletion arrives late, deletes the new copy

VARIABLES
    r2up,       \* "up"; "down": nothing is answered in time; "half": it answers a HEAD but no GET or PUT
    object,     \* what the bucket has for each blob: "none", "good" or "bad"
    old,        \* objects in the last days before they expire
    spoiled,    \* blobs whose object went bad once: each can only once
    disk,       \* blobs in Buildfarm's cache: always whole, as it hashes what it stores
    queue,      \* blobs waiting for the uploader
    recall,     \* blobs found in the bucket just now (store.go: present)
    doubt,      \* blobs that couldn't be read just now (store.go: bad)
    deleting,   \* corrupt objects whose deletion is on its way: none with KeepsObjects
    said,       \* what the client was last told of each blob, and by whom
    got,        \* what the action has read of each blob
    losses

vars == <<r2up, object, old, spoiled, disk, queue, recall, doubt, deleting, said, got, losses>>
bucket == <<object, old, spoiled>>
store == <<queue, recall, doubt, deleting>>
client == <<said, got>>

\* "late": present, though the object was about to expire. Only without LeavesMargin.
Present == {"disk", "r2", "late"}

TypeOK ==
    /\ r2up \in {"up", "half", "down"}
    /\ object \in [Blobs -> {"none", "good", "bad"}]
    /\ old \subseteq Blobs /\ spoiled \subseteq Blobs /\ disk \subseteq Blobs
    /\ queue \subseteq Blobs /\ Cardinality(queue) <= QueueSize
    /\ recall \subseteq Blobs /\ doubt \subseteq Blobs /\ deleting \subseteq Blobs
    /\ said \in [Blobs -> {"unasked", "missing"} \cup Present]
    /\ got \in [Blobs -> {"no", "good", "bad"}]
    /\ losses \in 0..MaxLosses

\* An empty disk, as after a crash, and anything in the bucket.
Init ==
    /\ r2up \in {"up", "half", "down"}
    /\ object \in [Blobs -> {"none", "good"}]
    /\ old = {} /\ spoiled = {} /\ disk = {}
    /\ queue = {} /\ recall = {} /\ doubt = {} /\ deleting = {}
    /\ said = [b \in Blobs |-> "unasked"]
    /\ got = [b \in Blobs |-> "no"]
    /\ losses = 0

-----------------------------------------------------------------------------
\* The client asks (FindMissingBlobs). Buildfarm looks at its disk, then asks the delegate.

Answer(b, a) ==
    /\ said' = [said EXCEPT ![b] = a]
    /\ UNCHANGED <<r2up, bucket, disk, queue, doubt, deleting, got, losses>>

AnswerDisk(b) ==
    /\ said[b] = "unasked" /\ b \in disk
    /\ Answer(b, "disk") /\ UNCHANGED recall

Head(b) == r2up \in {"up", "half"} /\ object[b] # "none"

AnswerR2(b) ==
    /\ said[b] = "unasked" /\ b \notin disk
    /\ b \notin doubt
    /\ \/ b \in recall /\ Answer(b, "r2") /\ UNCHANGED recall
       \/ /\ Head(b) \/ ~AsksFirst
          /\ b \notin old \/ ~LeavesMargin
          /\ Answer(b, IF b \in old THEN "late" ELSE "r2")
          /\ recall' = recall \cup {b}

\* Not there, or not known in time: a HEAD took too long, the breaker is open. So it can be said at any time.
AnswerMissing(b) ==
    /\ said[b] = "unasked" /\ b \notin disk
    /\ LimitsWaits \/ r2up # "down" \/ b \in doubt
    /\ Answer(b, "missing") /\ UNCHANGED recall

Ask(b) == AnswerDisk(b) \/ AnswerR2(b) \/ AnswerMissing(b)

\* The client uploads, and the uploader sees the new file.
Upload(b) ==
    /\ said[b] = "missing"
    /\ disk' = disk \cup {b}
    /\ said' = [said EXCEPT ![b] = "disk"]
    /\ IF b \in queue \/ Cardinality(queue) < QueueSize
       THEN queue' = queue \cup {b}
       ELSE DropsWhenFull /\ queue' = queue
    /\ UNCHANGED <<r2up, bucket, recall, doubt, deleting, got, losses>>

-----------------------------------------------------------------------------
\* The action reads its inputs, once every one is said to be there.

Running == \A b \in Blobs : said[b] \in Present

ReadDisk(b) ==
    /\ Running /\ got[b] = "no" /\ b \in disk
    /\ got' = [got EXCEPT ![b] = "good"]
    /\ UNCHANGED <<r2up, bucket, disk, store, said, losses>>

\* Buildfarm keeps what it reads through. It hashes what it stores, but the reader has the bytes by then.
ReadR2(b) ==
    /\ Running /\ got[b] = "no" /\ b \notin disk
    /\ r2up = "up"
    /\ object[b] = "good" \/ (object[b] = "bad" /\ ~ChecksHash)
    /\ got' = [got EXCEPT ![b] = object[b]]
    /\ disk' = IF object[b] = "good" THEN disk \cup {b} ELSE disk
    /\ UNCHANGED <<r2up, bucket, store, said, losses>>

\* No disk has it, and the bucket doesn't, or is too slow, or its object is corrupt. The action fails with
\* a missing input, and the client begins again.
ReadFails(b) ==
    /\ Running /\ got[b] = "no" /\ b \notin disk
    \* The breaker is open only while the bucket makes trouble. It isn't modeled but for this.
    /\ \E asked \in IF RemembersUnasked \/ r2up = "up" THEN {TRUE} ELSE BOOLEAN :
         /\ doubt' = IF RemembersFailures /\ asked THEN doubt \cup {b} ELSE doubt
         /\ recall' = IF asked THEN recall \ {b} ELSE recall
    /\ deleting' = IF ~KeepsObjects /\ r2up = "up" /\ object[b] = "bad" THEN deleting \cup {b} ELSE deleting
    /\ said' = [c \in Blobs |-> "unasked"]
    /\ got' = [c \in Blobs |-> "no"]
    /\ UNCHANGED <<r2up, bucket, disk, queue, losses>>

Read(b) == ReadDisk(b) \/ ReadR2(b) \/ ReadFails(b)

-----------------------------------------------------------------------------
\* The uploader.

Put(b) ==
    /\ b \in queue /\ b \in disk /\ r2up = "up"
    /\ object' = [object EXCEPT ![b] = "good"]
    /\ old' = old \ {b}
    /\ recall' = recall \cup {b}
    /\ doubt' = doubt \ {b}
    /\ queue' = queue \ {b}
    /\ UNCHANGED <<r2up, spoiled, disk, deleting, client, losses>>

\* Evicted before its turn, already copied, or the bucket refused it.
GiveUp(b) ==
    /\ b \in queue
    /\ queue' = queue \ {b}
    /\ UNCHANGED <<r2up, bucket, disk, recall, doubt, deleting, client, losses>>

\* The scan for files that were dropped.
Scan(b) ==
    /\ b \in disk \ queue /\ Cardinality(queue) < QueueSize
    /\ queue' = queue \cup {b}
    /\ UNCHANGED <<r2up, bucket, disk, recall, doubt, deleting, client, losses>>

\* The deletion arrives, or is given up.
Delete(b) ==
    /\ b \in deleting
    /\ deleting' = deleting \ {b}
    /\ IF r2up = "up" THEN object' = [object EXCEPT ![b] = "none"] /\ old' = old \ {b}
                      ELSE UNCHANGED <<object, old>>
    /\ UNCHANGED <<r2up, spoiled, disk, queue, recall, doubt, client, losses>>

\* What is remembered for a while is forgotten. TIME: a blob is in doubt for a minute. The client, whose
\* action failed, asks again sooner.
Forget(b) ==
    /\ \/ b \in recall /\ recall' = recall \ {b} /\ UNCHANGED doubt
       \/ b \in doubt /\ said[b] # "unasked" /\ doubt' = doubt \ {b} /\ UNCHANGED recall
    /\ UNCHANGED <<r2up, bucket, disk, queue, deleting, client, losses>>

-----------------------------------------------------------------------------
\* What nobody here decides.

R2Changes ==
    /\ r2up' \in {"up", "half", "down"} \ {r2up}
    /\ UNCHANGED <<bucket, disk, store, client, losses>>

Age(b) ==
    /\ object[b] # "none" /\ b \notin old
    /\ old' = old \cup {b}
    /\ UNCHANGED <<r2up, object, spoiled, disk, store, client, losses>>

\* TIME: an object that wasn't old when the client was told of it outlives the build: the margin is a day.
\* What is remembered as just found is at most 30 s old.
Expire(b) ==
    /\ b \in old /\ said[b] # "r2" /\ (b \notin recall \/ ~LeavesMargin)
    /\ object' = [object EXCEPT ![b] = "none"]
    /\ old' = old \ {b}
    /\ UNCHANGED <<r2up, spoiled, disk, store, client, losses>>

Spoil(b) ==
    /\ object[b] = "good" /\ b \notin spoiled
    /\ object' = [object EXCEPT ![b] = "bad"]
    /\ spoiled' = spoiled \cup {b}
    /\ UNCHANGED <<r2up, old, disk, store, client, losses>>

\* Buildfarm evicts a file that no action has in use.
Evict(b) ==
    /\ b \in disk /\ got[b] = "no" /\ losses < MaxLosses
    /\ disk' = disk \ {b}
    /\ losses' = losses + 1
    /\ UNCHANGED <<r2up, bucket, store, client>>

\* The machine crashes and starts with an empty disk. Bazel tries again what was cut off.
Crash ==
    /\ losses < MaxLosses
    /\ disk' = {} /\ queue' = {} /\ recall' = {} /\ doubt' = {} /\ deleting' = {}
    /\ got' = [b \in Blobs |-> "no"]
    /\ losses' = losses + 1
    /\ UNCHANGED <<r2up, bucket, said>>

Done == \A b \in Blobs : got[b] # "no"

Next ==
    \/ R2Changes \/ Crash
    \/ \E b \in Blobs :
        \/ Ask(b) \/ Upload(b) \/ Read(b)
        \/ Put(b) \/ GiveUp(b) \/ Scan(b) \/ Delete(b) \/ Forget(b)
        \/ Age(b) \/ Expire(b) \/ Spoil(b) \/ Evict(b)

\* Only the client is sure to go on. Nothing is asked of the bucket or the uploader: they may stand still
\* for ever.
Spec ==
    /\ Init /\ [][Next]_vars
    /\ \A b \in Blobs : WF_vars(Ask(b)) /\ WF_vars(Upload(b)) /\ WF_vars(Read(b))

-----------------------------------------------------------------------------
\* When the client is told "present", the blob is on the disk or in the bucket.
TruthfulWhenSaid ==
    [][\A b \in Blobs :
        said[b] = "unasked" /\ said'[b] \in Present => b \in disk \/ object[b] # "none"]_vars

\* If it was the bucket that had it, it stays there until the action has read it: it isn't expired, and not
\* deleted. It can still go bad or be out of reach. Of a blob that was on the disk nothing can be promised:
\* it can be evicted before it was copied.
StaysInR2 == \A b \in Blobs : said[b] \in {"r2", "late"} /\ got[b] = "no" => b \in disk \/ object[b] # "none"

\* No action runs on a corrupt input.
NothingCorrupt == \A b \in Blobs : got[b] # "bad"

\* The build ends, whatever the bucket does.
Finishes == <>Done
=============================================================================
