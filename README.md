# grotz

[Buildfarm](https://github.com/buildfarm/buildfarm), a remote cache and remote execution for Bazel,
on one [Fly.io](https://fly.io) machine that sleeps when nobody builds. For one person's projects.

One image holds Valkey (Buildfarm's Redis), the Buildfarm server, one worker (Ubuntu 24.04, GCC 13, git, curl, zip, unzip, zstd) and a small proxy.
Buildfarm can't check who is connecting, so the proxy does: every call needs a key. The machine stops
after 10 minutes without a call that has it, and the next call starts it again. The cache is on a
volume and stays.

## What it costs

[Fly's prices](https://fly.io/pricing.md) in Virginia on 13 December 2026, for a month with 40 hours awake:

| | | |
| --- | --- | --- |
| Machine, performance-16x, 32 GB | 40 h × $0.7332 | $29.33 |
| Volume | 200 GB × $0.15 | $30.00 |
| Image while asleep | 1.4 GB × $0.15 | $0.21 |
| Outgoing traffic | 10 GB × $0.02 | $0.20 |
| | | **$59.74** |

Asleep all month it is $30.21. A single build costs at least 10 minutes awake, 12 cents. History in
Neon from 13–15 December 2026: 18.8 hours awake over three active days (6.27 hours per active day;
12.98 hours on the busiest day). Projected from that real usage, 30 days is about 188 hours awake:
$137.92 machine + $30.00 volume + $0.21 image + ~$0.20 traffic ≈ **$168 a month**. Per hour awake the machine is $0.7332. If something keeps it awake all month, the
machine is 730 h × $0.7332 = $535.24, so set a spending alert.
Anyone who knows the address can wake it for 2 minutes at a time, which is why the name below is random
and kept secret.

## Set up

You need `fly` and `gh`, both signed in, and a copy of this repository on GitHub. In a fork, first turn on
workflows in its Actions tab.

```bash
repo=YOUR_NAME/grotz # the copy; in a fork, gh would take the original
app=grotz-$(openssl rand -hex 6)
key=$(openssl rand -hex 32)
fly apps create "$app"
fly ips allocate-v4 --shared --app "$app"
printf 'GROTZ_KEY=%s\n' "$key" | fly secrets import --stage --app "$app"
fly tokens create deploy --app "$app" --expiry 8760h | gh secret set FLY_API_TOKEN --repo "$repo"
printf '%s' "$app" | gh secret set FLY_APP --repo "$repo"
gh workflow run deploy.yml --repo "$repo"
printf 'build:fly --remote_executor=grpcs://%s.fly.dev\nbuild:fly --remote_header=x-grotz-key=%s\n' "$app" "$key"
```

Without the shared IPv4, the first deploy would add an IPv6 address of its own and print it in the public log.

The last line prints what goes into `user.bazelrc` in each project. Keep that file out of git. When the
workflow is done, check the server with `GROTZ_KEY=$key test/smoke.sh "grpcs://$app.fly.dev"`.

There are no releases or version tags. Deploying `main`'s image with `deploy.yml` is the artifact; run
that workflow again after a merge to ship it, and sibling repositories pick it up through the app's
address and key (nothing to migrate).

A deploy builds the image first. Then it stops the one machine, so it waits until the machine sleeps, which is when nobody has called for
`IDLE_MINUTES` (`wait-idle.sh`, for at most 60 minutes, then it deploys nothing and fails: run it again).
Run it with `now` to deploy at once, the executors too. A call that arrives while the deploy runs can fail, and so
can a build that starts just then; the `retr` flags below carry a build over a short restart. `grotz pool deploy`
and `grotz tenant deploy` wait the same way (`GROTZ_DEPLOY_NOW=1` doesn't). A waiting run holds back a later one, so
cancel it before a `now` run. A machine that never sleeps (`IDLE_MINUTES=0`) always needs `now`. One that failed runs
no build, so it isn't waited for.

In the project's `.bazelrc`:

```
build:fly --extra_execution_platforms=@toolchains_buildbuddy//platforms:linux_x86_64
build:fly --extra_toolchains=@toolchains_buildbuddy//toolchains/cc:ubuntu_gcc_x86_64
build:fly --platforms=@toolchains_buildbuddy//platforms:linux_x86_64
build:fly --jobs=8
build:fly --remote_download_minimal
build:fly --remote_timeout=10m
build:fly --remote_retries=12
build:fly --remote_retry_max_delay=20s
build:fly --remote_header=x-grotz-client=OWNER/REPO/laptop
build:fly-readonly --config=fly
build:fly-readonly --noremote_upload_local_results
try-import %workspace%/user.bazelrc
```

and in `MODULE.bazel` (the module only describes the compiler; it doesn't need BuildBuddy):

```
bazel_dep(name = "toolchains_buildbuddy", version = "0.0.4")

buildbuddy = use_extension("@toolchains_buildbuddy//:extensions.bzl", "buildbuddy")
buildbuddy.platform(buildbuddy_container_image = "UBUNTU24_04_IMAGE")
buildbuddy.gcc_toolchain(gcc_major_version = "13")
```

Then `bazel test --config=fly //...`. The first time, run `bazel test --config=fly --remote_retries=0 //...`:
a wrong address then fails at once, and not after the 105 seconds of waiting below. The flag goes
after `--config=fly`, which would set it back.

The two `retr` lines keep a build alive while the machine restarts, for example in a deploy. By default Bazel
tries a failed call again 5 times, with 3 seconds of waiting in all, and then the build fails. With them it
tries again 12 times, with about 105 seconds of waiting, and runs the lost steps again. How long a restart may take
depends on when the tries fall, not only on that sum: after the machine is back it takes two of them, one to
learn that a step is lost and one to run it. On 2026-12-29, on an Apple M3 Max with Bazel 9.3.3 and the machine
in Docker (not tried on Fly, where a proxy sits in between), one build for each restart, with
`BAZEL_FLAGS="<flags>" test/restart.sh IMAGE arm64 0 20 45 60`:

| flags | machine away, until it was ready again |
| --- | --- |
| none | failed at 7, 27, 51 and 67 s |
| `--remote_retries=10 --remote_retry_max_delay=60s` | passed at 6 and 27 s, failed at 52 and 66 s |
| `--remote_retries=12 --remote_retry_max_delay=20s` | passed at 7, 26, 52 and 66 s |

A deploy of a new image also empties the cache, and with it what the build has made so far. On 2027-01-01 (Bazel
9.3.3, the machine in Docker on the same Mac, `EMPTY=1`), with steps that need what earlier ones made:

| flags | machine away, then back with an empty cache |
| --- | --- |
| none | failed at 7 s |
| `--remote_retries=12 --remote_retry_max_delay=20s` | passed at 7 and 27 s |

So if all builds have the two flags, and grotz has no executors, a deploy needs no quiet moment: run `deploy.yml` with
`now`. The builds that run then take longer, as their running steps start again. That isn't tried on Fly yet, and holds
only while the machine is away for less than about a minute: a deploy takes about 25 s, but a machine that is slow to stop
has up to 2 minutes for it. With executors, wait for the quiet moment: one that is awake on the old image would
work for the new machine ([#136](https://github.com/tinkworks/grotz/issues/136)).

They also apply to every other error that Bazel tries again, so what doesn't go away takes longer to show:

- A machine that is gone: about 105 s and the tries themselves, not 3 s. A failed compile or test still shows
  at once.
- A full cache in which every file is in use: the step runs again on each try, up to 13 times and not 6, and
  each try can wait 30 s for room. A step of 5 minutes then takes over an hour to fail, not half an hour.
- A call that stands still each time, with `--remote_timeout=10m`: about 2 hours, not 1.
- An input that the machine says it lacks each time, however often it is uploaded: 12 more tries, not 5.

So don't raise them further, and leave them out of a config that uses only the cache, which can do without the
machine but would wait for it.

### A key for each repository

With `GROTZ_ROOT`, one grotz serves several tenants, each with its own key and its own part of the action
cache. A tenant is a repository, `owner/repo`. Nothing is stored for it: its key is derived from the root and
its name. Without `GROTZ_ROOT` there is only the shared key, `GROTZ_KEY`, which must be set in any case.

```bash
root=$(openssl rand -hex 32) # keep it: every tenant's key comes from it
printf 'GROTZ_ROOT=%s\n' "$root" | fly secrets import --app "$app"
printf 'grotz-key/v1/%s' OWNER/REPO | openssl dgst -sha256 -hmac "$root" | sed 's/.* //' # OWNER/REPO's key
```

(`openssl` shows the root to other users of the computer while it runs.) The repository's `user.bazelrc` then
has its key, and its name next to it:

```
build:fly --remote_executor=grpcs://APP.fly.dev
build:fly --remote_header=x-grotz-tenant=OWNER/REPO
build:fly --remote_header=x-grotz-key=KEY
```

Each header must be there exactly once. Every action must name the tenant too, in the property
`grotz-tenant` of its execution platform. The platform above already has properties, and then Bazel ignores
`--remote_default_exec_properties`, so the repository adds a platform of its own, in `platforms/BUILD.bazel` for
example:

```
platform(
    name = "grotz",
    exec_properties = {"grotz-tenant": "OWNER/REPO"},
    parents = ["@toolchains_buildbuddy//platforms:linux_x86_64"],
)
```

and names it in `.bazelrc` in place of the other one:

```
build:fly --extra_execution_platforms=//platforms:grotz
build:fly --platforms=//platforms:grotz
```

Laptop, CI and lanes must all use that platform, or they don't share results. A change to it starts with an
empty action cache. For `Execute` and `UpdateActionResult` the proxy reads the action from the cache, and refuses
the call with `PERMISSION_DENIED` unless the action names the caller's tenant, once. Results that Bazel made on
its own computer are checked the same way: it uploads the action before the result (`UploadManifest.upload`,
Bazel 9.3.3). A client that doesn't can't store results. What else is refused:

- A property only in the `Command`'s platform doesn't count. Buildfarm supports version 2.3 to 2.11 of the API, in
  which the `Action` has the platform; Bazel sends both.
- Digests other than SHA-256, and compressed messages (compressed files are fine).
- A tenant gets only the calls Bazel makes by default: not the list of operations, the remote downloader or
  `--experimental_remote_cache_chunking`. `/metrics`, `/records` and what is under them show every tenant's
  calls, so they need the shared key.

The shared key stays the tenant `legacy`: it is sent without `x-grotz-tenant`, and with `GROTZ_ROOT` set it
writes only results of actions without the property.

`GROTZ_REVOKED`, a secret like the others, takes keys back. It is a list with commas and no spaces:
`OWNER/REPO` means that no key of that tenant works, and `OWNER/REPO=1` that only its key of generation 1
does, which is derived from `grotz-key/v1/OWNER/REPO#1`. The machine doesn't start with a list it can't read.
To change every tenant's key, change `GROTZ_ROOT`.

### One for each tenant

A tenant is a key, not an app. A tenant is a repository, `owner/repo`, and every tenant uses the same
grotz: one app, one machine, one volume. Nothing is made for a new one. Each call names its tenant in
`x-grotz-tenant` and proves it with that tenant's key in `x-grotz-key`. The keys are not stored anywhere:
both sides derive them from one root secret, `GROTZ_ROOT`, as the lower-case hex of HMAC-SHA256 with the
root as the key over `grotz-key/v1/owner/repo` (generation 0) or `grotz-key/v1/owner/repo#N` (generation
`N`). `GROTZ_REVOKED` is a comma-separated list of the exceptions: `owner/repo` means no key works,
`owner/repo=N` means only generation `N` does. `GROTZ_KEY` stays as it was, for clients that send no
tenant. What one tenant can see of another's is under "What is and isn't isolated".

`grotz tenant` runs this for you. It needs `fly`, signed in, and takes the app's name from
`~/.config/grotz/app`. There is no release of it yet: install it from a copy of this repository, with
[Rust](https://rustup.rs) (the version in `rust-toolchain.toml` is fetched by itself):

```bash
cargo install --locked --path crates/grotz     # again after an update of the copy
# once: the name of the app. Set app again in a new terminal: it is the one from "Set up", and fly apps list has it
(umask 077; mkdir -p ~/.config/grotz; printf '%s\n' "${app:?}" > ~/.config/grotz/app)

grotz tenant init-root                    # once: makes the root and sets GROTZ_ROOT on the app
grotz tenant add owner/repo               # prints the key and the lines for user.bazelrc
grotz tenant show owner/repo              # prints them again
grotz tenant rotate-key owner/repo        # a new key; the old one stops working
grotz tenant remove owner/repo --yes      # revokes the key; `add` later gives a new one
grotz tenant list                         # names and states, no keys
```

The key of a tenant that is new works at once, because it needs nothing on the app. `init-root`,
`rotate-key`, `remove` and `add` of a removed tenant set a secret, which restarts the machine, so they
wait until it sleeps, as a deploy does (`GROTZ_DEPLOY_NOW=1` doesn't). If setting it fails, the command
says that the change is not live; run it again to finish. A key that was revoked never works again. `remove` sets the
secret even if the tenant is revoked already: another machine may have added it again. The app always gets the whole
list, so a change also finishes those of other tenants that had stopped, and first names each tenant whose key that ends.

Two files in `~/.config/grotz` (or `$GROTZ_CONFIG_DIR`), both mode 600, are all there is to keep, and both belong in
your backup:

- `root`: never printed, never overwritten. `init-root` won't make a new one for an app that already has
  `GROTZ_ROOT`; copy the old file instead.
- `revoked`: every tenant, its generation and whether it is revoked. Fly can't give a secret back, so
  `GROTZ_REVOKED` is made from this file and replaced whole each time.

With an older copy of `revoked`, a change would let revoked keys work again. So each change also sets a secret
named `GROTZ_LIST_<number>_<random>`, and the file has that name in a `marker` line. Before a change, `grotz`
lists the names of the app's secrets. If it finds a marker that the file doesn't know, another machine changed
tenants, and it refuses. It then says how to make one file of the two that keeps every revocation of both, and how
to set it. Don't copy one over the other: each may have a removal that the other lacks. It also refuses without the
file, or with an empty one, if the app has a list. The first change that the tool makes on an app without a marker
takes the file for the newest, and says so.

Change tenants from one machine at a time. Only commands on the same machine keep each other out: `fly` has no
command that takes a lease. `grotz` looks at the markers right before and right after it sets the list, so of two
machines that change tenants at the same moment, at least one fails. It says that they clashed, and how to put it right,
if Fly's list of secrets shows that by then. The list can be a little behind, or the look at it can fail too; then the
message says so, and the same command, run again, says whether they clashed.

`--dry-run` prints the commands, with the secrets and the shared
app's name blotted out, and changes nothing.

#### Moving a repository to its key

One repository at a time, and after the app is deployed from a version that knows tenants:

1. Once: `grotz tenant init-root`. Jobs of [mek](https://github.com/tinkworks/mek) derive their own keys, so
   they need the same root as `MEK_GROTZ_ROOT`, set from the file without printing it, once mek sends the
   tenant ([mek#544](https://github.com/tinkworks/mek/issues/544)).
2. In the repository, a pull request gives its actions the platform property `grotz-tenant=owner/repo`
   (`BUILD` and `.bazelrc`).
3. `grotz tenant add owner/repo`. Set the repository's `GROTZ_KEY` secret to the key, point `GROTZ_APP` at
   the shared app, and have the workflow's `user.bazelrc` step add
   `--remote_header=x-grotz-tenant=owner/repo`. Do the same in the laptop's `user.bazelrc`.
4. The first build has no action cache hits, because its actions are new to grotz. The files are still in
   the cache.
5. A repository that was on an app of its own goes last, after one build of its `main` on the shared app
   has filled the cache.
6. When the history has shown no call from the tenant `legacy` for 7 days, retire the old key: give
   `GROTZ_KEY` a new value that no client has.

#### Tenants with their own app

Before the pool, a tenant had an app, a volume and a key of its own. `create` no longer makes one. For
one that exists, named without a slash, these work as before (`executors` and `deploy` run in a copy of this
repository):

```bash
grotz tenant show acme             # the app, its URL and the lines for user.bazelrc
grotz tenant rotate-key acme       # a new key, which restarts the machine; prints the lines
grotz tenant destroy acme --yes    # removes the app and its volume, and its executors
grotz tenant executors acme 2      # two executor machines that wake when actions queue; fewer destroys the others
grotz tenant deploy acme           # redeploys the tenant, then its executors, with the count kept
```

Each tenant's app and key are kept in `$GROTZ_TENANT_DIR` (default `~/.config/grotz/tenants`), one file for
each, mode 600. Names and keys go to stdout only; what `fly` prints is shown only if a step fails, with
both blotted out. `destroy` refuses the app that pool tenants use, and all of them refuse a tenant whose app, or one of
whose executors, is in the pool of executors now ("A second machine"). Set `GROTZ_FLY_ORG` to create executor
apps in an organization.

`executors TENANT COUNT` gives a tenant 0 to `GROTZ_MAX_EXECUTORS` (2) executor machines, each its own app
named `grotz-exec-<12 hex digits>` with a 40 GB volume, a private flycast address and no public one (see
"A second machine"). After a failure, run the same command again: it finishes what is half made or half removed.
An executor that this `fly` doesn't see isn't destroyed: `executors` refuses, and with `--yes` forgets it and says so.
It creates or destroys apps to reach the count, deploys each on the image the
tenant's machine runs, and sets that machine's `PRIVATE_PORTS`, `PRIVATE_ALLOW` and `EXECUTORS` as
secrets, which outlive its deploys. An executor refuses to run on another image than the tenant's
machine, so a tenant with executors must be redeployed with `deploy TENANT`, not `fly deploy`: it deploys
the tenant from this copy of the repository, then runs `executors` with the count kept in the tenant's
file. Running it again changes nothing more (it restarts the tenant's machine once for the secrets). If
the deploy fails, the executors are left alone; if the executors step fails, it exits with an error
that says the tenant is deployed but its executors are not, and to run `executors TENANT COUNT`. It reads the image id over `fly ssh`, so it
wakes the tenant's machine, unless Docker here has the image. Executor names are kept in the tenant's file.

### Who writes results

Everyone who has the shared key can store results, and so can everyone with a tenant's key, for that tenant. By
[decision](https://github.com/tinkworks/grotz/issues/15), only two kinds of client do:

| Client | Writes results? | Flags |
| --- | --- | --- |
| CI on `main` | yes | `--config=fly` |
| The owner's laptop | yes | `--config=fly` |
| Pull request jobs | no | `--config=fly-readonly` |
| Lanes and agent workers | no | `--config=fly-readonly` |

`--noremote_upload_local_results` (the whole of `fly-readonly`, besides `fly`) stops Bazel from
uploading the results of actions it ran on its own machine. It does not stop the rest:

- With remote execution, an action runs on grotz, and grotz stores its result. The flag doesn't change
  that. Only a client that doesn't execute remotely (`--remote_cache` instead of `--remote_executor`)
  is fully read-only.
- Bazel still uploads the inputs of actions that run on grotz, and still reads everything.
- Nothing checks it. A client that leaves the flag out writes, because the key allows it. This is a
  convention, not enforcement: grotz has no read-only key.

A pull request can change `.bazelrc` and the workflow, so this holds only for pull requests you trust.
Revisit it when [mek](https://github.com/tinkworks/mek) runs pull requests from strangers.

`x-grotz-client` says who is calling, as `owner/repo/kind` with kind one of `laptop`, `ci`, `lane` or
`mek` (a CI workflow or a lane sets it with `--remote_header=x-grotz-client=OWNER/REPO/ci` on the
command line, which comes after the `.bazelrc`). It is only recorded in the history, never checked and
never used to decide anything: anyone with the key can write anything there. The proxy keeps printable
ASCII only, trimmed, at most 200 bytes. It is optional.

### From another Fly app

A machine of another app in the same Fly organization, CI runners for example, can call grotz without
going through the internet. Give grotz a private address once:

```bash
fly ips allocate-v6 --private --app "$app"
```

and point Bazel there:

```
build:fly --remote_executor=grpc://APP.flycast:8081
```

Traffic between machines in the same region is free, so put those machines in `iad` too. Use
`.flycast`, not `.internal`: only the first goes through Fly's proxy, which wakes grotz. The key is
needed all the same.

### Files in R2

The cache is one volume, and it starts empty after a crash or with an image that changes Buildfarm, its
settings, the packages or the sandbox. With a [Cloudflare R2](https://developers.cloudflare.com/r2/) bucket
behind it, every file that enters the cache is also copied there, and what the volume doesn't have is read
from there. The results of actions (the action cache) are there too, so after a crash, or on a new machine with
the same image, the same build is all hits.

It is off, and not even a process more runs, until four secrets are set: `R2_ENDPOINT`
(`https://<account>.r2.cloudflarestorage.com`), `R2_BUCKET`, `R2_ACCESS_KEY_ID` and `R2_SECRET_ACCESS_KEY`, of
a token that may read and write objects in that bucket only. Put them in a file, and import it, so that they
aren't on a command line:

```bash
test/r2-live.sh r2.env                            # optional: latencies, and whether the bucket checks hashes
fly secrets import --app "$app" < r2.env
```

**If the bucket has a lifecycle rule that deletes objects, set `R2_EXPIRE_DAYS` to its days** (at least 3), and
change both together. grotz can't read the rule. It calls objects missing in their last day, and copies a file
that is still in the cache again after half the time. With a wrong number, or none, a build can be promised a
file that the rule deletes before it is read; Bazel then has to upload it again.

- `proxy store` runs outside the network namespace, as its own user, and is the only process with the
  bucket's key. It copies new files, 16 at once and at most 64 MB a second together, and packs the large ones.
- `proxy delegate` runs inside it, without the key, and is Buildfarm's read-only storage behind the cache. Only
  its user can reach the store's socket for files, and only `proxy serve` the one for results. It is started again when it ends. If the store ends, its blobs are
  missing until the next start.

**Results.** When an action has run, or Bazel has uploaded a result, a copy goes to the bucket as
`ac/<image>/<tenant>/<action>`. At the start grotz lists the names of this image's results. When Buildfarm has no
result and the list has its name, grotz asks R2 once, for 300 ms at most, gives what it finds to Buildfarm and asks it
again. Buildfarm looks for the files before it gives the result out.

- A result is copied only when all its files are in the bucket, and counts there for no longer than the oldest
  of them (`R2_EXPIRE_DAYS`). It waits for them up to 30 minutes. A stop waits 12 s for it, as for files.
- Another image starts without results, as before: the compiler in `/usr/bin` may be another. Each tenant has its
  own, and so does the shared key. An action that is marked as not to be cached isn't copied.
- `GROTZ_ROOT` or not, the shared key keeps no result in the bucket for an action with the property `grotz-tenant`.
- A result that Buildfarm still has isn't copied again. So with a lifecycle rule, one that is older than the rule is a
  hit only until the disk is lost. Nor is one copied that a stop left waiting, or whose caller lost its
  connection while the action ran.

- Results of earlier images stay in the bucket if no lifecycle rule deletes them.

A miss costs a build no time, but in the first moments after a start, while the list isn't whole. Without the list, each
miss would wait for R2, and actions wait for one another: in a build of rust-build's `rb-core`, 37 deep, that was 4% of
the time with an R2 that takes 40 ms, and 7% with 80 ms. Each action that runs costs one PUT more, and each start one
for every 1000 results. After 5 lookups in a row that took too long there are none for 30 s.

**R2 can cost hits and a little time, not builds.** A file counts as present only if R2 said so in the last 30
s, and if it can arrive, at the speed seen lately, in the minute that the worker has for all inputs of an
action. A question has half a second, and a millisecond more for each file in it, up to 3 s. What isn't
answered by then is missing, and Bazel uploads it. Every file from R2 is hashed before its last byte is given
out. A wrong one is logged and counted, and is missing until the next copy replaces it. It isn't deleted,
because a slow reader could then delete the good copy.

**A slow R2 costs a build about 10 s**, and up to about 20 s with the action that has to begin again. The
store adds up the time that builds wait because of R2, over all calls together: while one stands still, or
while calls take more than 250 ms each and bring less than 10 MB a second in all. At 10 s, or after 5 failures
in a row, reads under way end, and R2 isn't asked until a read of a file that was slow goes well. If it is
slow again, that costs 2 s, and R2 is left alone for four times as long each time, up to 10 minutes, until it
has done well for 10 minutes. What is just fast enough isn't stopped: then 1000 small files take 2 s, and 1 GB
takes 100 s. A file that couldn't be read is missing for a minute. `grotz_store_lost_milliseconds_total` has
the time lost.

**An R2 that says it has files and doesn't** is left alone too. Bazel tries an action 6 times, and each try can find
only one missing file more. So 3 files that R2 had promised in the last 30 s, and then didn't have or had wrong, stop
all questions, and every file is missing at once. An answered question doesn't undo such a file, and only 20 good
reads in a row do. One damaged file, however many read it, one that a lifecycle rule deletes, or one that R2 never
promised stops nothing. R2 is asked again when one small object can be read as it was stored. If it breaks 2 more
promises, the pauses get longer as above.

**Files of 1 MB and more are packed** with gzip, level 1, if that takes off a tenth. Half a megabyte of each is tried
first. Rust's libraries and test binaries shrink to about 30%. Two files are packed at once, at the lowest priority,
each on one thread and in memory: a PUT needs the packed length and hash first. That is up to 256 MB for each, and what
would be larger is sent as it is. Reading and packing count in the 64 MB a second too. Small files don't wait for large
ones, and new large files go before old ones. What is being packed when a stop's 12 s are over is left for the next
start.

A packed object has the same name, and the metadata `grotz-packed` with both sizes, so one HEAD is still enough. The
hash is that of the unpacked file, and unpacking stops one byte after the length that the file must have. Every read
starts at the file's beginning, as before, for the hash. If the connection breaks, it goes on inside the packed
object, and nothing comes twice. The speeds and limits above count the bytes that R2 sends, not those that come out.
Unpacking takes one thread for each read, at 240 MB a second on an Apple M3, so only an R2 that sends one file faster
than that would be quicker without. An earlier grotz takes a packed object for one of the wrong size, and copies the
file again.

**What was copied is remembered** in `/data/store/uploaded`, 14 bytes for each file. So a start compares the names
in the cache with that list, and copies what was dropped (the queue holds 65,536 files) or cut off by a stop.
It reads no file and asks R2 nothing but whether one small object is still there, which tells it if the
bucket was emptied. A million names take a few seconds. The machine doesn't stay awake for copies: it has
the 10 minutes after the last call, and at a stop 12 s for what still waits.

**Cost.** R2 takes $4.50 for a million PUTs and $0.36 for a million reads or HEADs, after 1 and 10 million free
each month, about $0.02 for a GB each month, and nothing for reading out; Fly takes $0.02 for each GB sent there.
For a file below about 200 KB the PUT costs more than a month of storage. A million files of 2 KB cost
$4.50 once, and then 4 cents a month. Small files are copied all the same: an action with one input or output
missing gains nothing from the others. With `R2_EXPIRE_DAYS`, a file that stays in the cache is copied again
every half of that time, and each copy costs a PUT and its bytes: with 30 days, a million files that stay cost
$9 a month. `grotz_store_upload_size_bytes` counts them by size.

The counters are at `/metrics/store`, with the key as for the others below: reads (`hit`, `miss`, `error`,
`corrupt`), uploads, drops, the queue, bytes (`grotz_store_upload_sent_bytes_total` counts them packed), how long calls take, and `grotz_store_breaker_open`, 1 while R2
isn't asked. `grotz_store_results_asked_total` has the lookups of results, and `grotz_results_restored_total` in
`/metrics/proxy` those that became a hit.

Don't use Bazel's `--remote_cache_compression` with it: Buildfarm can't read a file compressed that is only in
R2. The read fails, and for the next minute the file is missing, so that Bazel uploads it or makes it again.

## Turn it off

```bash
fly scale count 0 --app "$app"   # nothing can wake it; deploy again to turn it on
fly apps destroy "$app"          # deletes it, with its volume
```

`fly volumes list --app "$app"` shows what is still billed after the first.

## History

With a [Neon](https://neon.com) database, the proxy keeps a row for every call that has the key, in a
table `calls`: when it started, the method, its gRPC status, how long it took, the bytes each way, and
what Bazel says about it (tool and version, invocation, action id, mnemonic, target, configuration), and
the `x-grotz-client` header; for a call with a tenant's key, the tenant; and for a remote action, which
machine ran it and for how long. So
**the targets and action ids of every project that builds here go to Neon.** Calls without the key and
Fly's health checks aren't kept.

To turn it on, create a Neon project and hand its address to Fly without printing it:

```bash
printf 'DATABASE_URL=%s\n' "$(neonctl connection-string --project-id YOUR_PROJECT)" |
  fly secrets import --app "$app"
```

Without `DATABASE_URL` nothing is recorded and nothing changes. The proxy never waits for the
history: when it falls behind, calls go unrecorded, and when Neon fails, a batch is tried three times
and then dropped, with one line in the log. A process outside the proxy's network namespace sends
rows every 5 seconds or every 500 rows, and the last ones when the machine goes to sleep.
So Neon's compute wakes only while the machine is awake, and sleeps again after its own idle time
(5 minutes by default).

Builds, with cache hits (status 0) and misses (status 5):

```sql
select invocation, min(at) as started, count(*) as calls,
  count(*) filter (where method like '%/GetActionResult' and status = 0) as hits,
  count(*) filter (where method like '%/GetActionResult' and status = 5) as misses
from calls group by invocation order by started desc limit 20;
```

Three columns say who called and which machine did the work:

- `tenant`: whose key the call had, as `owner/repo`. It is null for the old shared key, like every row
  from before tenants; the queries call both `legacy`.
- `worker`: the machine that ran a remote action: `main` for the main machine, and for an executor the
  first 12 hex digits of the SHA-256 of its worker's name. That name holds the app's name, which
  isn't stored in clear; someone who can read this database could still work it out from the hash. To
  find an executor's rows:
  `printf %s '<EXECUTOR_NAME>:8982' | shasum -a 256 | cut -c1-12`.
- `exec_ms`: how long the action's program ran, without the queue and the fetching of inputs.

`worker` and `exec_ms` are null on every other call, for a result that came from the cache, and when
the proxy didn't see the answer: it was too large to inspect, or Bazel had to pick the call up again
with `WaitExecution`. The proxy adds new columns to an existing table by itself.

Who uses what, by tenant and client over the last 30 days (`client` is what the caller says it is, and
empty without the header). `cache_hits` are the action cache lookups that found a result, and
`remote_actions` the `Execute` calls:

<!-- test: usage -->
```sql
select coalesce(tenant, 'legacy') as tenant, client, count(*) as requests,
  sum(bytes_in) as bytes_in, sum(bytes_out) as bytes_out,
  count(*) filter (where method like '%/GetActionResult' and status = 0) as cache_hits,
  count(*) filter (where method like '%Execution/Execute') as remote_actions,
  max(at) as last_use
from calls where at > now() - interval '30 days'
group by 1, 2 order by 1, requests desc;
```

What each tenant wrote to the cache a day, and its share of that day. This counts what clients
uploaded: what remote actions write goes to the cache without passing the proxy, so it isn't here,
and a share of these bytes is not a share of everything the cache took in:

<!-- test: written -->
```sql
select day, tenant, bytes_written,
  round(100.0 * bytes_written / nullif(sum(bytes_written) over (partition by day), 0), 1) as percent
from (
  select (at at time zone 'UTC')::date as day, coalesce(tenant, 'legacy') as tenant,
    sum(bytes_in) as bytes_written
  from calls
  where at > now() - interval '30 days' and method like any (array['%.ByteStream/Write',
    '%.ContentAddressableStorage/BatchUpdateBlobs', '%.ActionCache/UpdateActionResult'])
  group by 1, 2
) as daily
order by day desc, bytes_written desc;
```

Cost per tenant and month, in dollars, at the prices in "What it costs". It is an estimate from the
calls:

- The main machine counts as awake from each call until 10 minutes after it ends (`IDLE_MINUTES`). A
  minute with calls is split evenly among the tenants that had one then, and all awake minutes,
  those that nobody claimed too, are shared out in proportion.
- An executor counts as awake while it ran actions and for 5 minutes after each. Its minutes are
  split by its tenants' `exec_ms`.
- The volumes are shared out in proportion to the machine minutes. Set `volume_gb` to what you have.

<!-- test: cost -->
```sql
with price as (
  select 0.7332 as machine_hour, 0.15 as gb_month,
    200 as volume_gb, -- the main machine's; add 40 for each executor
    interval '10 minutes' as main_idle, interval '5 minutes' as executor_idle
), call as (
  select date_trunc('month', at, 'UTC') as month, coalesce(tenant, 'legacy') as tenant, worker, exec_ms,
    at as began, at + millis * interval '1 millisecond' as ended
  from calls
), span as ( -- the calls, to the minute
  select distinct month, tenant, date_trunc('minute', began) as first,
    date_trunc('minute', ended) as last, date_trunc('minute', ended + main_idle) as asleep
  from call, price
), main_awake as (
  select month, count(distinct minute) as minutes
  from span, generate_series(first, asleep - interval '1 minute', interval '1 minute') as minute
  group by month
), claimed as (
  select distinct month, tenant, minute
  from span, generate_series(first, last, interval '1 minute') as minute
), claims as (
  select month, tenant, sum(1.0 / tenants) as minutes
  from (select month, tenant, count(*) over (partition by month, minute) as tenants from claimed) as c
  group by month, tenant
), main as (
  select month, tenant,
    a.minutes * c.minutes / sum(c.minutes) over (partition by month) as minutes
  from claims as c join main_awake as a using (month)
), ran as (
  select month, worker, tenant, greatest(exec_ms, 1) as exec_ms,
    ended - exec_ms * interval '1 millisecond' as began, ended
  from call where worker <> 'main' and exec_ms is not null
), executor_awake as (
  select month, worker, count(distinct minute) as minutes
  from ran, price, generate_series(date_trunc('minute', began),
    date_trunc('minute', ended + executor_idle) - interval '1 minute', interval '1 minute') as minute
  group by month, worker
), executor as (
  select month, tenant, sum(a.minutes * share) as minutes
  from (
    select month, worker, tenant,
      sum(exec_ms) / sum(sum(exec_ms)) over (partition by month, worker) as share
    from ran group by month, worker, tenant
  ) as s join executor_awake as a using (month, worker)
  group by month, tenant
), used as (
  select month, tenant, main.minutes as main_minutes, coalesce(executor.minutes, 0) as executor_minutes
  from main left join executor using (month, tenant)
), cost as (
  select used.*, (main_minutes + executor_minutes) / 60 * machine_hour as machine_usd,
    volume_gb * gb_month * (main_minutes + executor_minutes)
      / sum(main_minutes + executor_minutes) over (partition by month) as volume_usd
  from used, price
)
select to_char(month at time zone 'UTC', 'YYYY-MM') as month, tenant,
  round(main_minutes, 1) as main_minutes, round(executor_minutes, 1) as executor_minutes,
  round(machine_usd, 2) as machine_usd, round(volume_usd, 2) as volume_usd,
  round(machine_usd + volume_usd, 2) as total_usd
from cost order by 1, total_usd desc;
```

What the rows can't say: when a machine really started and stopped, so the time to start, wakes by
scanners, deploys and metrics reads are missing; an executor's real idle wait, which is learned and
can be 1 minute or more than 5; executor time of actions without `worker` (all rows from before the
column); and the image and outgoing traffic, which are small. A month without calls has no rows,
though its volumes are billed, and the current month is charged its volumes in full.

The slowest actions, by mnemonic:

```sql
select mnemonic, count(*), percentile_cont(0.5) within group (order by millis) as median_ms, max(millis)
from calls where method like '%/Execution/Execute' group by mnemonic order by max(millis) desc;
```

Queue wait is in `queue_ms` on each `/Execution/Execute` row: the proxy reads the final
`ExecuteResponse.result.execution_metadata` (`worker_start_timestamp` minus `queued_timestamp`) from
the action's response stream, so queue wait can be read per repository (`client`). Older rows and
calls whose response was too large to inspect have none:

```sql
select split_part(client, '/', 1) || '/' || split_part(client, '/', 2) as repository,
  count(*) as actions, round(avg(queue_ms)) as mean_queue_ms,
  round(percentile_cont(0.5) within group (order by queue_ms)::numeric) as p50_queue_ms,
  round(percentile_cont(0.95) within group (order by queue_ms)::numeric) as p95_queue_ms
from calls
where method like '%Execution/Execute' and queue_ms is not null
group by 1 order by actions desc;
```

## Metrics

Buildfarm serves Prometheus metrics inside the machine, and the proxy forwards them to callers with the
key (a scrape counts as activity, so it keeps the machine awake like a call):

```bash
curl -fsS -H "x-grotz-key: $key" "https://$app.fly.dev/metrics"         # server
curl -fsS -H "x-grotz-key: $key" "https://$app.fly.dev/metrics/worker"  # worker
```

- **Queue wait:** `queued_time_s` histogram (seconds from an action's `queued_timestamp` to its
  `worker_start_timestamp`), `queue_size{queue_name="cpu"}`, `dispatched_operations_size`,
  `pre_queue_size`, `operations_stage_load`.
- **Per repository:** server gRPC metrics carry `x_grotz_client` from the `x-grotz-client` header
  (`grpc_server_handled_total`, `grpc_server_handling_seconds_*`).
- **Worker execution and cache:** `execution_time_ms`, `input_fetch_time_ms`, `execution_slot_usage`,
  `input_fetch_slot_usage`, `cas_size`, `cas_entry_count`, `cas_ttl_s`.

## Build results

With a bucket, grotz keeps a web page for each build: whether it passed, which targets failed with their
errors, the tests that failed, some metrics and the end of the terminal's output. Bazel prints its address.
The pages are in an S3-compatible bucket (Cloudflare R2 here), so reading one doesn't wake the machine.

In `user.bazelrc`, next to the other lines with the key:

```
build:fly --bes_backend=grpcs://APP.fly.dev
build:fly --bes_header=x-grotz-key=KEY
```

and in the project's `.bazelrc`:

```
build:fly --bes_results_url=https://RESULTS_HOST/t/OWNER/REPO/
build:fly --bes_upload_mode=nowait_for_upload_complete
build:fly --bes_timeout=10s
```

With a tenant's key, add `--bes_header=x-grotz-tenant=OWNER/REPO`. Pages of the old shared key are all under
`t/legacy/legacy/`. CI needs `--test_output=errors` too, for the output of failed tests to be on the page.
Deploy with the settings below before adding these lines.

**Keep the last two lines.** By default Bazel waits for the events at the end of a build, and a build that
passed fails if they can't be sent, for example because the key is wrong or the machine doesn't answer: with
Bazel 9.3.3, exit code 38 or 45. With `nowait_for_upload_complete` it never fails the build. The next build
waits for what is left, at most `--bes_timeout`. A CI machine that goes away in the moment the build ends can
leave the page without its end; `bazel shutdown` as the last step sends what is left. Once grotz has the key it acknowledges every event, and a
slow or failing bucket shows only in the machine's log.

### What is kept

| Kept | Never kept |
| --- | --- |
| The command's name (`build`, `test`), the target patterns, Bazel's version | The command line and options |
| Start, end, exit code | The environment, the user and the host |
| Targets that failed, and how many were built | Workspace status and build metadata |
| Failed actions: target, mnemonic, exit code | The commands of actions |
| Failed tests: status, attempts, duration | Files and test logs |
| Numbers: actions, where they ran, times | Everything else that Bazel sends |
| Errors (32 KB each, 50 at most) and the last 256 KB of the terminal's output | |

Of more than 320 KB of output at once, the middle is left out, and errors in it too.

The terminal's output is text that programs print, so secrets can be in it. Before it leaves the proxy's
network namespace, grotz removes its own keys, what looks like a secret (`password=`, `Authorization:`,
GitHub and AWS keys, private keys and others), the options that `--announce_rc` prints, the commands and
environment that `--verbose_failures` prints, and terminal control codes. That is best effort: **a test that
prints a secret in some other form puts it on the page.** So the pages need a login. Paths of the machine that
ran Bazel, with its user's name, can be on them too.

A build's id is no secret, since public CI logs print it. It doesn't open a page.

### Who can write a page

- The tenant in a page's address comes from the key, and the id must be a UUID, so no tenant can write to
  another's pages.
- A finished page is never replaced: the bucket is told to store it only over the unfinished page of the
  same build. A second build with the same id gets no page, and the machine's log says so.
- Whoever has a tenant's key can still send made-up events, for a build that never was or that hasn't ended.
  If events came over more than one connection, the page says so, and if two clients sent them at the same
  time, it says not to rely on it.

A page is first written at the first failure, then at most every 30 seconds, and at the end. If Bazel is
killed, it says that no end was reported. If the machine restarts during a build, what came before is missing,
and the page says that too. At most 32 builds of a tenant and 128 in all are kept at once; the others go on
without a page.

The stream of events is open for as long as the build, so it keeps the machine awake, for 2 hours at most if
nothing comes. In the history it is one call, `.../PublishBuildToolEventStream`, and its `millis` is the length
of the build, not of a slow call. "When calls stand still" leaves it out.

### Turn it on

Without all four settings nothing changes. The owner does this once:

1. Create an R2 bucket for nothing else. In its settings, add an object lifecycle rule that deletes objects
   after 30 days. Leave its public `r2.dev` address off.
2. Create an R2 API token with "Object Read & Write" for that bucket only.
3. Create an [Access](https://developers.cloudflare.com/cloudflare-one/applications/) application for the
   host that will show the pages, with a policy that lets in only you. For more tenants, make one for each
   path `t/OWNER/REPO`. Do this before the next step, or the pages are public until you do.
4. In the bucket's settings, connect that host as a custom domain. Open a page in a private window: it must ask
   for a login.
5. Hand the settings to Fly without printing them, for example from a file that you then delete:

   ```bash
   fly secrets import --app "$app" < results.env
   ```

   ```
   RESULTS_ENDPOINT=https://ACCOUNT_ID.r2.cloudflarestorage.com
   RESULTS_BUCKET=...
   RESULTS_ACCESS_KEY_ID=...
   RESULTS_SECRET_ACCESS_KEY=...
   ```

Only one process gets these, `proxy results`, as a user of its own outside the proxy's network namespace.

## When calls stand still

The proxy watches every call but `Execute` and `WaitExecution`, which are silent while an action runs. It
keeps records on the volume, over sleeps, restarts and deploys, and also when the cache starts empty:

```bash
curl -fsS -H "x-grotz-key: $key" "https://$app.fly.dev/records"          # one JSON line for each event
curl -fsS -H "x-grotz-key: $key" "https://$app.fly.dev/records/threads"  # Buildfarm's threads at that time
curl -fsS -H "x-grotz-key: $key" "https://$app.fly.dev/metrics/proxy"    # counts since the last start
```

| `event` | When |
| --- | --- |
| `quiet` | A call had no byte for 30 s, and it is the only one or others make progress |
| `stall` | Two or more calls had no byte for 30 s, and no call made progress: what #76 looked like |
| `over` | No call stands still any more; `seconds` since the first record |
| `slow` | A call ended after a minute or more |
| `cut` | The caller gave up on a call after 10 s or more, for example at Bazel's `--remote_timeout` |

Each names up to 100 calls: method, client, target, bytes each way, seconds since the last byte
(`quiet_seconds`), the longest time without one (`longest_seconds`), and `waits_for`, the side it waits for.
In `slow` and `cut` that is the side it waited for in its longest silence, and it is missing if the call was
never seen silent (the proxy looks every 5 s). Of a `ByteStream.Write` there is also `write`: the blob's size and a
short hash of the upload id (both from the resource name), how far the messages that the proxy has read got
(`write_offset`, `data`, `finish_write`, `client_ended`; `parse: unknown` if it couldn't read them), and how many
other open calls upload under that id. The values of `waits_for`:

- `the client to send`, `the client to read the answer`: look at the client or the network. If many uploads
  wait for Buildfarm at the same time, `the client to send` can also mean that they have filled their
  connection's window (256 MiB), and hold it up.
- `buildfarm to read the upload`, `buildfarm to answer`: look at the threads. `start.sh` writes them down
  when a `quiet` or a `stall` begins, at most every 2 minutes, for the server and the worker.

`quiet`, `stall` and `over` are in the machine's log too, as numbers only. The threads are there in full,
because a JVM prints them to its output. The records take at most about 16 MB, and the last 20 files of threads stay. Reading them wakes the machine and keeps it awake, like a call.
An executor has no proxy, so it keeps no records; the calls it makes to the main machine over the private
link aren't watched either.

Buildfarm's warnings and errors are on the volume too, on the main machine and on each executor, because
Fly keeps only about the last 100 lines of a machine's log: `/data/jvm/worker-errors.0.log` (the newest),
and on the main machine `server-errors.0.log`, at most 3 files of 5 MB each. Read them with `fly ssh console`.
If a JVM crashes, its report is there too, as `hs_err_<pid>.log`.
A build that failed with `Error creating exec dir` has an entry there with the file and the cause.

## Limits

The cache drops the files used longest ago, whosever they are, so a tenant that writes a lot pushes out the
others'. `GROTZ_LIMITS` limits what a tenant may write in 24 hours, as `owner/repo=SOFT:HARD` in GB (10⁹
bytes), with commas and no spaces. `*` is for every tenant that isn't named. The old shared key is never
limited, unless it is named `legacy`. Without the variable nothing is counted or refused, and with a list the
proxy can't read, the machine doesn't start.

```bash
printf 'GROTZ_LIMITS=%s\n' 'YOUR_NAME/big=70:280,*=35:140' | fly secrets import --app "$app"
```

- Over the soft limit, the log gets one line. Nothing is refused.
- Over the hard limit, the tenant can only read until enough of what it wrote is more than 24 hours old: uploads,
  new results and remote actions fail at once with `PERMISSION_DENIED`, which says how much it was and until about
  when. An upload is cut off where it passes the limit. A build whose results are all in the cache passes. One
  that runs its actions locally and only uses the cache passes too, with a warning.

So a hard limit stops remote execution. Set it against a runaway, not as a budget: the cache holds about 140 GB.

What counts is the bytes of uploads, also of those that fail, and the sizes of what remote actions made,
for the tenant that asked. It is a little less than what is written: of a directory that an action made, only
the list of its files counts; compressed uploads count as they are sent; and an action whose caller left before
it ended isn't counted. Actions that run when the limit is passed still finish. The window moves on by whole
hours. What was counted is saved each minute and when the machine stops, in `/data/records/usage.json`; if that
file is damaged, the log says so and everybody starts at 0.

It doesn't reserve room: a tenant under its limit still pushes out others' files. It can't say how much a
tenant has stored either, because files are shared by content and nobody owns one.

`/metrics/proxy` has each tenant's last 24 hours (`grotz_tenant_uploaded_bytes`, `grotz_tenant_output_bytes`,
`grotz_tenant_result_updates`, `grotz_tenant_executions`), its limits, and the calls refused since the start
(`grotz_tenant_refused_calls_total`). In the history, `over_limit` is `soft` or `hard` for the calls of a
tenant that was over one.

## What is and isn't isolated

**Whoever has the key can run any program on the machine.** That is what remote execution is. Each
action runs as its own unprivileged user, with no network, no way to the machine's host (vsock), no view
of other processes, Valkey or the key, and its own `/tmp`.

No action can change a file of the cache. A name or path that would leave the action's directory is refused
(`FAILED_PRECONDITION`, which Bazel doesn't try again). The server checks the names of inputs and the paths of
outputs, and the worker checks them again before it writes anything. Only the worker checks the directories
that a test's variables name and outputs below a symlink, just before it creates those directories, when the
inputs are there already. The action sees the cache read-only, and its inputs belong to another user. After an
orderly stop, the next start keeps the files that the worker listed when it stopped. It checks the contents of
any other file, and deletes the file if they aren't what its name says. If the worker could not write that
list, the next start is empty.

Not isolated:

- All actions share one Linux kernel and one user. A kernel exploit gets everything.
- An action can read the whole cache, so every project's sources and outputs, and every file in the image
  that isn't kept from ordinary users.
- An action can also read the log of Buildfarm's JVMs, with their threads during a stall. The records of
  calls are closed to it.
- Whoever has the shared key can store a wrong result that others with it then use. With a tenant's key
  ([above](#a-key-for-each-repository)) that reaches only the same tenant: no other tenant can write a result that
  it would use, and the shared key can't either. Don't give it to pull requests
  from strangers. For your own lanes and pull requests, [only CI on `main` and the owner's laptop
  write](https://github.com/tinkworks/grotz/issues/15); see "Who writes results" above.
- Tenants are kept apart in what they write, not in what they read. The files are one store for all, where the
  same file is kept once, and a tenant can ask for any file or result whose digest it knows. By the point
  above, its actions can read all of them, so don't put repositories together that mustn't see each other's
  sources.
- CPU and memory aren't limited, and the cache drops what was used longest ago, whosever it is ([Limits](#limits)
  bounds what a tenant writes). An action can slow the others down or make them run out of memory.

To change the key, import a new one with the line above, without `--stage`.

### A second machine

`ROLE=executor` runs an execution-only worker on another machine, using this one's server, Valkey and
CAS. The main machine's proxy opens a few extra ports on its private (6PN) address and forwards each
connection to the same port on loopback inside, where the service listens: `PRIVATE_PORTS=8980,8981,6379`
(server, worker CAS and Valkey), and only addresses in `PRIVATE_ALLOW` (IPs or CIDRs) are let in; every
other connection is closed. `grotz pool` sets these only when they changed, because that
restarts the main machine once more. The executor reaches them by the main machine's private name
(`<app>.internal`), and its own worker address is given back as `EXECUTOR_NAME`. The main worker is
registered in Valkey as `127.0.0.1:8981`, the name Buildfarm gives the executor for writing outputs
back, so on the executor `proxy forward` sends that address to the main machine's `8981`. It does the same
for `6379`, and holds a connection for up to 30 s while the main machine restarts. An executor that connected
by itself asked for work 3,086 times without a pause when a deploy did that (2026-12-29). Every action an
executor has in hand when the main machine restarts is still lost, however short the restart. Its cache
(`CACHE_BYTES`, 30 GB of a 40 GB volume) is kept only across orderly stops, and it refuses to start
unless the cache and `EXEC_SPACE_BYTES` (4 GB) for actions fit in `/data`. It refuses to start
unless `MAIN_IMAGE_ID` matches its own image id, since actions don't name the compiler. That is the image the
main machine had when the executor was deployed, so each connection on the private link also begins with the
executor's image id, and the main machine passes nothing on before it has found it to be its own. An executor that was
awake while the main machine was deployed with another image (`now`) so gets no action from it, and stops. The executor
runs its worker outside the network namespace (it must reach this machine), but each action still runs
in the sandbox's own namespaces, which have no network. `test/executor-role.sh` runs both roles locally.

`grotz pool` keeps one pool of executors for all tenants. Each is its own app, since Fly mounts a volume only in
its app, but there is one for each executor, never one for each tenant.

```bash
grotz pool status                     # each executor's machine, image, volume and public addresses
grotz pool count 2                    # two executors; fewer needs --yes, as their volumes go too
grotz pool deploy                     # the main app from this copy, then every executor on its image
grotz pool adopt-executor APP         # an executor made elsewhere joins, with its volume
grotz pool adopt-main APP --yes       # a grotz of its own becomes an executor, on its volume
```

Run all but `status` in a copy of this repository, whose `fly.toml`, `Dockerfile` and `fly-executor.toml.in` they
deploy. It needs `fly`, the main app's name and key in `~/.config/grotz/app` and `key`, and for
`deploy` Docker. It keeps the pool in `~/.config/grotz/pool` (mode 600), allows at most
`GROTZ_MAX_EXECUTORS` (4), and waits until nobody builds before it restarts a machine. After a failure, run the
same command again: it does what is left. An executor that this `fly` doesn't see isn't destroyed: `count` refuses, and
with `--yes` forgets it and says so. `--dry-run` first reads from Fly and prints what would change.
A new executor gets a 40 GB volume, a private flycast address and no public one. `CACHE_BYTES` follows
from the size of the volume that is there: 85% of it, less the 4 GB for actions.

`adopt-main` releases the app's public addresses and removes every secret but the key. The volume stays,
but what the app kept on it as a main machine (cache, results, records) is deleted when it first starts as an
executor. `start-executor.sh` refuses to run on a main machine's volume without `DROP_MAIN_DATA=yes`, which
only `adopt-main` sets.

To let `deploy.yml` deploy the pool after the main app, give it the executors' apps, and a token that may
deploy them too (the one in "Set up" is for the main app only). Without `FLY_EXECUTORS` it deploys only the main app:

```bash
sed -n 's/^executors=//p' ~/.config/grotz/pool | tr -d '\n' | gh secret set FLY_EXECUTORS --repo "$repo"
fly tokens create org --expiry 8760h | gh secret set FLY_API_TOKEN --repo "$repo" # for every app of the organization
```

Set `FLY_EXECUTORS` again when the pool changes. With executors, `deploy.yml` first builds `grotz` from the commit that it
deploys, with the toolchain and crates that the commit pins; if that fails, or
`FLY_EXECUTORS` isn't a list of apps, nothing is deployed. Without them it needs only
`wait-idle.sh`. An executor that was left on an old image would mix two
compilers' results, so the main machine lets nothing of it through (above), and each wake request names the
main machine's image: an executor with another one answers 409 and stops. An executor and a main machine of which only
one has the check on the link refuse each other in the same way, whatever their images, until both are deployed.

Executors wake on demand. `EXECUTORS` on the main machine names them (`<executor app>.flycast,...`). Every 2
seconds the main machine's proxy reads Buildfarm's queue; once actions have waited 10 seconds it wakes one
executor, after each further 30 seconds of queueing one more, and it asks again each minute while they
queue. It takes first those that should still be awake, then those that it woke before for a tenant that
builds now, whose files they have, then the order of `EXECUTORS`. It remembers this only while it is awake
itself. It can't reach the executors from its
network namespace, so `proxy wake`, a process outside it that holds only the key and the names, sends each
a POST to `http://<app>.flycast:8080/wake` with the key. Fly's proxy starts a stopped machine when that
arrives (`[[services]]` in `fly-executor.toml.in`), so no Fly API token is on a machine that runs actions.
An executor takes a wake request only with the key (`GROTZ_KEY`, the main machine's), but Fly starts the
machine for any connection from the organization's private network, so a machine without the key can
make it run for its idle wait, never longer.
An executor that starts while the main machine is down stops again: its worker gives up after about 40 seconds, and
`start-executor.sh` ends one that hasn't connected after 100. Fly doesn't start it again (`policy = "never"`),
only the next wake request does. Such a start empties its cache. A worker that has connected and still lists a big
cache isn't stopped, however long that takes.

An executor is woken for the builds that have an action waiting or running at that moment, and the main
machine logs which. While one of them has an action open, the main machine asks the executor every 30
seconds to stay. After that it stops itself in order once no action has fetched inputs, run or written
outputs for a while. A build that starts later, when nothing queues, doesn't add to this, but Buildfarm
gives its actions to any worker that is awake, and an executor doesn't stop while it has one.

The while is learned for each tenant, and with the old shared key for each repository in `x-grotz-client`:
the main machine sees the gaps between a tenant's builds (by Bazel's invocation id), and each request asks
for the 75th percentile of the last 20 gaps plus a minute, the longest of the tenants the executor was
woken for. Builds that usually come more than 15 minutes apart get the least, 1 minute, because waking
again costs a few seconds and waiting costs the machine's hour. A tenant with fewer than 3 gaps, or calls
without the header, get 5 minutes. The main machine stays awake while a
build runs, since Bazel's calls are open, and keeps executing actions itself.

## Sharing the machine

Buildfarm runs actions in the order they came, so a build of a thousand actions holds up everybody who comes
after it. With `GROTZ_FAIR=1` on the main machine, the proxy forwards at most 24 `Execute` calls for each
machine awake (16 run and 8 fetch their inputs) and holds the rest. When one ends, the next comes from the
tenant with the fewest forwarded, and between equals from the one whose last turn is longest ago; within a
tenant the oldest goes first. So two tenants that both have enough
to do get half each, and one alone gets everything. Nothing that runs is stopped: a tenant that arrives waits
until an action of the others ends. All calls with the old shared key are one tenant.

- Bazel needs no setting. It sees a held action as queued: after 20 s, and every 20 s from then on, the proxy
  sends what Buildfarm would. If the connection breaks meanwhile, Bazel sends the action again.
- A slot can be taken without any work behind it, for example by an action that asks for more cores than any
  machine has. So once a call has waited 30 s and its tenant has less than its even share (the slots divided by
  the tenants that wait or have one, at least 1), every tenant gets its share at once, above the limit, until a
  slot comes free again. Those calls wait in Buildfarm's queue, behind what is there.
- Calls for an action that is running already take no slot: Buildfarm runs it once for all of them.
- Buildfarm goes on with the actions of a cancelled build, and starts those in its queue. So they keep their slots until
  they end, 65 minutes at most, and the machine doesn't sleep meanwhile. A build that comes back after a broken
  connection finds its actions in the slots they had.
- Held calls wake executors as queued ones do. A new executor gets work once Buildfarm counts it, up to 30 s
  after it has started.
- `held_ms` in the history is how long a call was held, 0 if it wasn't, and null without `GROTZ_FAIR`; `queue_ms`
  doesn't include it. `/metrics/proxy` has `grotz_execute_slots`, `grotz_execute_slots_taken`, `grotz_held_calls`, and
  `grotz_stranded_calls` for the actions whose callers have gone.
- `GROTZ_FAIR_SLOTS` replaces the 24, for machines of another size.

Known limits:

- Nothing stops the actions of a cancelled build. The tenant's next build waits for them if they have its whole share.
  A cancelled action that no machine can run keeps its slot, and the machine awake, for the whole 65 minutes. As it is
  queued all that time, one more executor is woken every 30 s until all are awake. And `wait-idle.sh` gives up after
  60 minutes, so a deploy that waits for the machine to sleep can fail.
- After a restart the proxy doesn't know which actions Buildfarm still has. Each counts again once somebody asks for
  it, and until then more than the limit can be at work.
- A call that breaks off while it is held goes to the back of its tenant's line.
- A call whose client takes nothing of its answer for 30 seconds is ended, as if the client had gone.
- If a tenant's own calls keep its whole share without working, its other calls wait for them. That goes for all
  who use the old shared key together.
- The even share bounds how many actions of a tenant Buildfarm has, not how long they take. Behind actions of an
  hour each, a tenant's share waits in Buildfarm's queue until one ends or an executor comes.
- Calls that have just gone above the limit can be missing from the queue's length for up to 30 s, so a second or
  later executor can wake that much later.

## Against BuildBuddy

- No CI runner, and results pages only as far as "Build results" says. Without it, leave out the `--bes_*` flags.
- 16 cores, not 80 or more at once.
- The first call after a sleep waits for the machine.
- Actions have no network, and a limit of 10 minutes (tests: their own, up to an hour). They can't run
  32-bit programs or use io_uring.
- Outputs are files and directories: links arrive as copies of what they lead to. An action fails if it
  leaves something that can't arrive: a FIFO or socket, links in a circle, or a link out of its directory
  to anything but a readable file. A test's `TEST_TMPDIR` is exempt.
- The cache starts empty after a crash, a start that failed, a stop that couldn't save it (a full
  volume) or a deploy that changes the system packages, Buildfarm, its settings or the sandbox.
  Buildfarm doesn't check its files for damage, and the compiler isn't part of an action's key.
- A full cache drops the files used longest ago. An action whose input it drops while the action waits
  fails at once with the error that makes Bazel upload the input again and retry.

## Measured

Fly measurements on 2026-12-15, `iad`, `performance-16x` / 32 GB (16 cores), 100 GB volume, with the
machine awake. Each row is the median of 3 runs of `test/measure.sh` (a cold build has a fresh local
Bazel output base and the remote cache still in use; then a no-op build and a one-line change in the
leaf crate):

| repo | commit | cold | no-op | one-line | critical path (cold / no-op / one-line) | remote actions / cache hits (cold / no-op / one-line) | command |
| --- | --- | --- | --- | --- | --- | --- | --- |
| [rust-build](https://github.com/tinkworks/rust-build) | 2bf786f | 22 s (21–22) | 0.5 s (0–1) | 14 s (13–15) | 3.3 s / 0.01 s / 13.3 s | 0/512; 0/0; 21/0 | `test/measure.sh --config rbe CHECKOUT crates/rb-core/src/random.rs` |
| [mek](https://github.com/tinkworks/mek) | 925a495 | 200 s (28–413) | 1 s (1–2) | 55 s (24–96) | 139.0 s / 0.01 s / 53.9 s | 281/427; 0/0; 23/0 | `test/measure.sh --config fly CHECKOUT crates/mek-core/src/lib.rs` |
| [waaagh](https://github.com/tinkworks/waaagh) | 5dcadf1 | 29 s (24–48) | 1 s (0–1) | 10 s (10–10) | 4.0 s / 0.00 s / 9.9 s | 0/445; 0/0; 17/0 | `test/measure.sh --config rbe CHECKOUT crates/waaagh-core/src/lib.rs` |

The cold column ranges because the remote cache was still warming for some rows: mek's 3 cold runs were
413, 200 and 28 s (cache hits 650, 427 and 708 of ~1100 actions); waaagh's were 48, 24 and 29 s;
rust-build's were 22, 22 and 21 s. mek's one-line runs were 24, 96 and 55 s under other builds on the
same machine. On the 50 GB volume a cold mek run had failed after 1963 s at the 35 GB cache cap
(5 targets `Internal: Error creating exec dir`, see #11); with 100 GB the cache cap was 70 GB. The
volume was then 145 GB (cap about 100 GB); since 2026-12-21 it is 200 GB, so the cap is about 140 GB.

From a stopped machine, time to the first accepted call was 6.0 s median (5.5–6.4 s, 3 runs): stop the
machine, then POST `Capabilities/GetCapabilities` with the key (gRPC framing as in `test/smoke.sh`).
The first build after wake, with an empty cache: rust-build `//crates/rb-core:unit` 110 s (critical
path 75.5 s, 117 remote / 19 cache hits), full `//...` 139 s (136.1 s, 357/19); waaagh full `//...`
100 s (70.6 s, 299/146). No `expireEntry ... waiting` line in `fly logs` during those cold builds (#18).

On 13 December 2026 in Docker on an Apple M3 Max (arm64), limited to 4 CPUs and 8 GB, with the Mac busy (load average 50 to 100):

| | | |
| --- | --- | --- |
| `docker start` to the first accepted call, empty cache | 1.1 to 3.4 s | `GetCapabilities`, with curl |
| The same after a stop, with a cache | 0.9 to 2.8 s | |
| Memory at idle | 273 MiB | `docker stats` |
| [rust-build](https://github.com/tinkworks/rust-build) at 1e3f456, one crate, nothing cached | 31 and 40 s, 877 MiB at most | `bazel test //crates/rb-core:unit` |
| All of it, with that crate cached | 61 s, 1.6 GiB at most | `bazel test //...` |
| One crate, all cached, after `bazel clean` | 1.4 s | `bazel test //crates/rb-core:unit` |

With `--jobs=80 --remote_download_minimal` and the `linux_arm64` platform and `ubuntu_gcc_arm64` toolchain.
Memory is without the file cache. On Fly the machine's start is included in the cold rows above.

### Measure your own

`test/measure.sh [--config fly] CHECKOUT [LEAF_SOURCE_FILE]` times a cold build (nothing in Bazel's output
base, the remote cache still used), a build with nothing changed and a build after one line of the leaf
file changed, and prints a row for the table below. It restores the file. Run it after a build of the same
commit has filled the cache. `--dry-run` prints the commands. Projects that name their grotz config `rbe`
(rust-build, mek, waaagh) need `--config rbe`.

| repo | date | cold | no-op | one-line | critical path | remote actions / cache hits |
| --- | --- | --- | --- | --- | --- | --- |
| [rust-build](https://github.com/tinkworks/rust-build) @ 2bf786f | 2026-12-15 | 110 s (`//crates/rb-core:unit`, cold output base, after wake) | 0.8 s (`//...`) | 16 s (`//...`, one line in `rb-core`) | 75.5 s / 0.0 s / 15.2 s | 117 remote / 19 cache hits; 16 action cache hits; 21 remote / 0 cache hits |
| [mek](https://github.com/tinkworks/mek) @ 925a495 | 2026-12-15 | 109 s (`//...`, retry after the failed cold; 1093 action cache hits, 14 remote) — see note | 0.7 s (`//...`) | 23 s (`//...`, one line in `mek-core`) | 99.6 s / 0.0 s / 22.0 s | 14 remote / 1093 action cache hits; 14 action cache hits; 29 remote / 0 cache hits |
| [waaagh](https://github.com/tinkworks/waaagh) @ 5dcadf1 | 2026-12-15 | 100 s (`//...`, cold output base) | 0.7 s (`//...`) | 11 s (`//...`, one line in `waaagh-core`) | 70.6 s / 0.0 s / 10.3 s | 299 remote / 146 cache hits; 10 action cache hits; 17 remote / 0 cache hits |

## Buildfarm, patched

The server and the worker are Buildfarm 2.18.1 built from its source with
[`buildfarm/patches`](buildfarm/patches).

**`0001`, a full cache (#18).** Without the patch, when the cache is full and every file in it is in use, a write waits for room with no limit, until `reportResultDeadline` (60 s) puts the
action back in the queue. That fails, because its inputs are gone by then, so Bazel uploads them and runs
the action again: a loop with no end. With it, the write waits at most `spaceWaitDeadline` (30 s, a
setting of each storage) and the action fails with RESOURCE_EXHAUSTED, which Bazel retries (5 times,
or 12 with the settings above) and then reports. A directory fetch that fails this way gives back the room
it reserved and removes the directory it made, so the next fetch of it can succeed. 30 s is below both stage deadlines (60 s), whose
interrupt would start the loop again, so the limit usually comes first. Not always: those deadlines count
from the start of the stage, not of the wait, so a wait that starts more than 30 s into a stage (after a
slow upload, say), or a second wait in the same stage, can still lose to the 60 s interrupt and loop as
before.

**`0002`, an upload that is never read again (#76).** The server passes an upload on to the worker, and
while the worker is behind it doesn't ask the client for more. The worker's side says once, on another
thread, that it is ready again. Without the patch, that word was lost if it came between the server's look
and its note that it is waiting, and the upload then stood still until its client gave up. The worker takes
uploads with the same code, so both jars have the patch.

One such upload stopped everything else too, with the machine idle. In HTTP/2 its unread bytes filled the
window that all calls on a caller's connection to the proxy share, 1 MiB. That window is now 256 MiB, and
still 1 MiB for each upload (`proxy/relay.go`), so 256 uploads on a connection can stand still, whatever
stops them, before the other calls on it wait.

On 2026-12-28, on an M-series Mac (Buildfarm and Valkey without Docker, 32 files at a time, each uploaded by
6 clients over one connection), with 0.3 ms added in the server where the word was lost: before, the median
cache lookup took 12.8 s and the longest 28.8 s, and uploads stood until their time limit. With the proxy's
change alone, 0.04 s and 2.6 s, though the stuck uploads still ran into their limit; with the patch alone and
the same 0.3 ms, no upload was stuck. Without the added time the old code stopped by itself once in about
50,000 uploads. A heap dump then showed one upload that had lost the word, and 28 others and the lookups
behind it. That is the picture of the stops seen on Fly, where no dump was taken.

More uploads now reach Buildfarm's server at once, and their buffers are outside its heap. With the JVM's
default limit for those (2 GB, as the heap), 904 of 1404 uploads failed with 1000 at once, so `start.sh` sets
6 GB. With that none failed on the same Mac: 7456 uploads with 1000 at once, and 3768 with 2000, the most
`fly.toml` lets in. The peak differs a lot between runs, from 0.3 to 2.6 GB.

With 600 uploads at once, 5.7 to 6.5 GB went up in a run of 15 s, against 5.0 to 5.5 GB before (3 runs each,
alternating), and the median lookup beside them took 64 to 70 ms, against 42 to 52 ms. Through the proxy
alone, with a round trip of 30 ms, one upload of 16 MiB went at 29.8 MiB/s (28.5 before) and 32 at once at
985 MiB/s together (29.9 before).

**`0003`, a file lost from a full cache.** Three faults, seen while the cache makes room:

- Two actions on a machine fetch the same file. The second puts its copy in place just when the cache
  drops the first one's, so the copy is deleted and the cache still lists it. The action that needs it then
  fails with `Error creating exec dir` and `(MISSING)`, or with `storage conflict with existing key`. With the
  patch, the cache can't drop a file while a copy of the same file is being put in place.
- A read starts just when its file is dropped, and the file is stored again. The read then took the new file
  for the lost one and deleted it, with the same `(MISSING)` as the result. Now it leaves a new file alone.
- A file is dropped, stored again and dropped again before the first deletion is over. The second drop
  failed halfway, and from then on the cache tried to drop that same entry for ever and took no new files.
  With the patch, the second drop first finishes the first one's deletion. That is for files: a directory
  dropped twice like this can still fail one write.

If a file in use is gone from the disk when another copy of it arrives, the copy takes its place, with the
patch as without it. A write of that file that only starts then fails, in both.

On 2026-12-29, on an M-series Mac, a test with 8 threads that put 8 files into a cache with room for 6
never ended without the patch. With the third fault fixed it failed in seconds with files missing, and with
the first fixed too, still in 5 of 8 runs. With the patch, 20 of 20 runs of all the cache's tests pass. The
patch has that test and one that forces each fault.

**`0004`, why an input is missing.** The worker told only the client that an input was missing, and nothing
in its log said why. Now it logs the action, the file and the cause.

grotz carries the patches itself; `0001` isn't offered to Buildfarm (owner, 2026-12-21). A move to a later
Buildfarm release means applying them there and pinning the jars again. Upstream main (87d7c03,
2026-12-17) still has the wait with no limit, and `0001` applies to it with offsets only.

`buildfarm/build.sh` downloads the source by its tag and checksum and Bazel 9.3.0 by its checksum,
applies the patches, builds the jars and checks them against `buildfarm/jars-amd64.sha256` or
`jars-arm64.sha256`. The jars hold a native library, so there are some for each architecture; it
cross-compiles, so either kind of machine makes both. The Dockerfile's `jars` stage runs it.
After a change to a patch, pin the jars again:

```bash
docker build --target jars-tools --tag grotz-jar-tools .
out=$(mktemp -d)
for arch in amd64 arm64; do
  docker run --rm --memory=4g --entrypoint /buildfarm/build.sh --volume "$PWD/buildfarm:/buildfarm" \
    --volume "$out:/out" grotz-jar-tools --arch "$arch" --pin /out
done
```

Add `--test` to run the tests of the classes the patches change first. On 2026-12-21, on an M-series Mac
(Docker, 4 GB for the container), a build of the worker alone took 77 to 103 s, with the tests 96 s. With no
patches, it makes exactly the worker jars of the `bazelbuild/buildfarm-worker:2.18.1` image, for both
architectures.

## Run it here

```bash
docker build --tag grotz .
export GROTZ_KEY=$(openssl rand -hex 32)
docker run --detach --name grotz --privileged --env GROTZ_KEY --volume data:/data \
  --publish 127.0.0.1:8080:8080 --stop-timeout 120 grotz
test/smoke.sh grpc://localhost:8080        # on an ARM machine: ... arm64
test/stops.sh grotz                        # the same; stops and restarts a container of its own
test/evicted.sh grotz                      # the same; an input the cache drops before its action runs
test/full.sh grotz                         # the same; a cache full of files in use fails the action, in 40 s
test/tenants.sh grotz                      # the same; two tenants, each with its own key and results
test/executor.sh grotz                     # the same; a CAS-only worker and an execution-only worker
test/executor-role.sh grotz                # the same; ROLE=executor on its own machine, over the private link
test/results.sh grotz                      # the same; pages of builds, in a local S3 server
test/r2.sh grotz                           # the same; the second tier, with a bucket in a container; "works" or "breaks" as third argument runs one part
```

## License

[FSL-1.1-ALv2](LICENSE-FSL.md), the Functional Source License: the source is available, and no competing commercial service is allowed for two years, after which each release becomes Apache-2.0.
