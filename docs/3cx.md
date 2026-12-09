# 3CX

What the 3CX v20 configuration API does that a reader would not expect, and
what this integration does about it. The plugin is `internal/plugins/threecx`;
this is the companion to the comments in it.

One instance serves many phone systems. An MSP with thirty customers has at
least thirty PBXs, each with its own address and its own system-owner
extension; they are rows of one instance's **Customers** table, so the MSP runs
one endpoint, one tunnel and one ChatGPT connector rather than thirty of each.
Every tool takes a `customer` argument and `list_customers` says what the
choices are.

A business can run more than one of them, so a row is a *phone system* and the
**Business** column says which business owns it. One business, one or many
systems; tools take an optional `system` beside the `customer`.

## Customers and their phone systems

The Customers setting is a table (`settings.KindCollection`; see
[plugins.md](plugins.md)). Each row is one phone system:

| column | |
|---|---|
| Name | what this phone system is called; the row's identity, unique within the instance |
| Business | the business that owns it; empty means the row is its own business |
| Aliases | other names for *this system*, so "acme" finds "Acme Dental Group" and "branch" finds the second of two |
| Address | the PBX's FQDN, with a port where the console is not on 443 |
| System owner extension | the number or email to sign in as; needs the System Owner role |
| Password | that extension's web-client password, stored encrypted |
| Regions | optional: which region each department is in, as `Fairfax Clinic = Virginia; Bowie Clinic = Maryland`, for call reports by region |

**The Business column is why nothing broke.** A row that leaves it empty is its
own business, named as the row is named -- which is exactly what every row
meant before the column existed. A table filled in under the old shape keeps
its meaning, its names, its aliases and its answers, and needs no edit. What it
gains is that a business with a second 3CX can now be entered as one: two rows,
`Acme HQ` and `Acme Branch`, both naming the business `Acme Dental Group`.

Entering it any other way was not merely inconvenient, it was impossible. The
row table keeps the first column unique per instance
(`ux_plugin_rows_identity`), so a customer's two phone systems had to be two
rows with two different names -- and two differently-named rows are two
businesses to everything downstream: to `list_customers`, to the resolver, and
to the model reading them. The business and the phone system were one record,
and the storage made that record's name the key.

Each business and each phone system has an **identifier**: the name, lower
case, with everything that is not a letter or a digit turned into a hyphen.
`Acme Branch` is `acme-branch`. It is derived rather than stored, because there
is nowhere to store it -- the row's identity *is* its name -- so it is stable
for exactly as long as the name is, and `Config.Validate` refuses two names
that would shorten to one identifier. It exists because a name is prose: a
model repeating `"Acme Dental Group."` back is repeating a name, and
`acme-dental-group` is a token that survives the trip.

Rows are added, edited and removed one at a time on the Plugins page, each
saved as it is closed. Replacing one system's password never means retyping
another's. A file-provisioned host can supply them in `config.yaml` instead,
with the password as a reference so the file holds none:

```yaml
plugins:
  pbx:
    type: threecx
    settings:
      customers:
        - name: Acme HQ
          customer: Acme Dental Group
          aliases: [hq]
          host: pbx1.example
          extension: "100"
          password_ref: env:ACME_HQ_PASSWORD
        - name: Acme Branch
          customer: Acme Dental Group
          aliases: [branch]
          host: pbx2.example
          extension: "100"
          password_ref: env:ACME_BRANCH_PASSWORD
```

The key is still `customers`, because that is what is stored and what the row
still is for everybody whose businesses have one phone system each. Rows in the
dashboard win outright over the file when any exist.

An address is accepted the way a person writes one: `pbx1.example`,
`pbx1.example:5001`, or either with `https://` in front. A bare name and
port has to have the scheme prepended *before* it is parsed, because
`url.Parse` reads `pbx1.example:5001` as a scheme and an opaque body; the
port is then part of the host everywhere it matters, including the
transport's check that a request is going to the configured system. A
different port is a different phone system and is refused. The dashboard drops
a trailing slash on save and shows an https address without its scheme, while
`http://` stays visible because that one is the exception.

**A customer or a phone system added while the host runs is answerable at
once.** Saving a row reconciles the instance: the plugin is rebuilt from its
stored rows and remounted, and the tunnel bound to it is restarted so a
connector is not left serving the previous configuration. Nothing is restarted
by hand. A connected client does not even need to reconnect, because the tool
list does not change -- `customer` and `system` are names rather than enums of
them, so adding a business or a second PBX changes no schema and there is no
stale MCP metadata to invalidate. A row that cannot be built into a working
configuration -- two rows sharing an address, say -- leaves the previous set
serving and marks the instance unhealthy with the reason, rather than taking
the working customers down with the bad row.

**Resolution never guesses, at either level.** `customer` is matched against
every business name and identifier, *and* against every phone system's name,
aliases and identifier -- because a table where each business has one system
cannot tell the two apart, and because the names people already have in their
prompts are the ones `list_customers` used to report. An exact match wins.
Failing that, a fragment contained in exactly one candidate is taken --
"dental" for "Acme Dental Group" -- and a fragment that fits two is refused
with both named. `system` is then matched the same way, within that customer's
systems.

What each combination settles:

| given | answer |
|---|---|
| customer with one system | that system, as it always did |
| customer with several, no system | refused, with the systems and their identifiers |
| customer and system | that system, after checking it belongs to that customer |
| system alone | that system, if the identifier or alias fits exactly one on the instance |
| neither, one system configured | that system |
| neither, one business with several | refused, asking for the system |
| neither, several businesses | refused, with the businesses |

**Two rows of one business may not share a name or alias; two rows of
different businesses may.** "Server 1" is what everybody calls their first
one, and a global ban would make the aliases people actually want unusable. So
a word shared across businesses is legal in the configuration and refused at
the call -- `system: "main"` naming one of Acme's and one of Globex's is
answered with both, while `customer: "Globex", system: "main"` resolves inside
Globex and is not ambiguous at all. What `Config.Validate` does refuse is the
ambiguity that cannot be narrowed: two of one business's systems answering to
one word, a business's own name also naming somebody else's system, a business
with two systems one of which carries the business's name, and two rows on one
address.

**A name that names nothing is answered with where to add it.** There is
nothing here to read for a business mcpd has never been given, so the answer
says so, names the instance to open, and points at the Customers table on the
Plugins page. It also tells the model not to settle for the nearest configured
customer: answering confidently about somebody else's phone system is the
failure that wording exists to prevent. An instance with no customers at all
gets the same treatment rather than reporting its tools as broken. The
configured names are listed to ten, after which the count stands in for the
rest, because sixty of them would bury the sentence that says what to do. A
business with one system is listed with the aliases it also answers to -- a
refusal naming only the long form reads as though the short one was never going
to work -- and a business with several is listed with their identifiers, because
those are what the next call has to carry.

One resolver, and every tool goes through it. `TestResolve_EveryToolAcceptsAnAlias`
walks the registry and refuses to pass if a tool that takes a `customer` is not
in its table, then calls each one with a canonical name, an alias, a
differently-spelt alias and a fragment, and checks both that it resolved and
that it reached *that* customer's phone system rather than the other's. The two
tools that answer without reaching a phone system are named in the test rather
than inferred from a call that happened not to read anything, so a tool that
joins them cannot be covered by nothing. A tool
resolving customers its own way is the shape of bug that produces "it worked,
and then it did not".

**Every answer says where it came from.** Each result carries a `Source`:
`customer`, `system` and `system_id`. The customer alone was enough while a
business had one phone system and stopped being enough the moment it could have
two -- "Acme has 40 extensions" is a different claim from "Acme's branch has 40
extensions", and nothing downstream can tell them apart after the fact. For a
business with one system, `system` equals `customer` and nothing a caller reads
has changed.

`list_customers` reports the relationship rather than leaving it to be inferred
from names that look alike: each business carries `systems[]`, with each
system's identifier, name, aliases, address and health, and a `system_count`
beside it. A business with exactly one system also carries the flat `host`,
`reachable` and `last_error` it always carried, so a caller written before any
of this reads it unchanged. A business with several carries none of the three:
there is no honest single address for two PBXs and no honest single health when
one of them is down, and inventing one would be worse than the absence, which
sends a reader to `systems[]` where the answers are.

**Nothing is aggregated across a customer's phone systems.** No tool reads two
of them in one call. A model that wants an extension found across a customer's
estate calls the tool once per system -- `list_customers` gave it the
identifiers, and each answer names its own source -- and that is the whole of
the mechanism today. Adding a `system: "all"` to the read tools is a real
option and deliberately not taken yet: each answer carries its own count,
truncation note and failure, and the honest aggregate result has to carry a per
system breakdown of all three. That is a result shape worth designing on the
back of a question somebody actually asked, not on the guess that it will be
asked.

**Access is per instance.** Anyone who can reach the instance -- a key, a
tunnel, a ChatGPT workspace -- can ask about every customer on it. If some
people should see only some customers, those customers go on a second
instance. This is the trade the single connector buys, and it is written on
the setting's own help text so nobody discovers it later.

**Nothing is reached until asked.** Start signs in to no phone system: thirty
customers would be thirty sign-ins per restart, each counted by 3CX's
anti-hacking protection, to mark the plugin degraded over a customer nobody
had asked about. Health is what the last real call to each system found, a
system never asked about is not a problem, and `list_customers` with `check`
signs in to every one on demand when somebody wants to know which is wrong.

**Nothing crosses between phone systems.** Each has its own client, its own
token, its own rate limit, its own transport pinned to its own host, its own
health and its own support-bundle capture; there is no cache; and every answer
carries the business and the system it is about, so a result can never be read
as another customer's or as another of the same customer's. One PBX being down
leaves the others' tools working and names the failing one -- with its business
-- on the health report; only every one failing fails the plugin's start.

## The tools

Twenty-four reads, in ten groups, split by the question a technician is asking:

| | |
|---|---|
| `list_customers` | which businesses this instance serves, the phone systems each one runs, their aliases and whether the last call to each worked |
| `get_system_status` | health, licence, offline trunks, stopped services, disk, backups, and the findings in words |
| `list_services`, `list_active_calls`, `search_events` | which service is down, what is going through now, what the system has logged |
| `list_extensions`, `get_extension`, `list_devices` | who is registered, why one extension behaves as it does, what handsets exist |
| `list_trunks`, `list_inbound_rules`, `list_outbound_rules`, `search_directory` | where numbers come in, where they ring, how calls go out, what a number is |
| `list_ring_groups`, `list_queues`, `list_receptionists` | the things a call can land on that are not a person |
| `get_queue`, `list_music_on_hold`, `search_audio_usage` | one queue in full, the audio the system holds, and everything that names a given file |
| `get_schedule` | one department's office hours, holidays, time zone and whether somebody forced it open or closed |
| `list_blocked`, `list_sbcs` | what the system is refusing, and whether a remote site is connected |
| `search_call_history` | did the call happen, and what became of it |
| `aggregate_call_history`, `get_call_report` | a whole window counted in the background, with a CSV to download |
| `get_call_history_check` | why call history is failing or empty |
| `aggregate_support_bundle`, `get_support_bundle_report` | the support bundle, read into a digest; a last resort |

Every one is read-only and every one is idempotent. Every one but
`list_customers` takes `customer`, and every one of those takes an optional
`system` beside it.

## Default projections leak credentials

This is the fact the whole integration is shaped around.

`GET /xapi/v1/Users` with no `$select` returns, for every extension,
`AuthID`, `AuthPassword`, `DeskphonePassword`, `VMPIN` and `SIPID` -- the SIP
registration credentials, the handset's web password and the voicemail PIN for
the entire business. `SystemStatus` returns `LicenseKey`. `SipDevices` returns
`PhoneWebPassword` and `ProvLink`. `DeviceInfos` returns `InterfaceLink` and
`Parameters`, which are provisioning URLs, and a provisioning URL is a
credential wearing a different hat: a handset fetches its whole configuration
from it, SIP password included. `Phones` on a user carries
`ProvisioningLinkLocal` and `ProvisioningLinkExt`. A trunk carries
`AuthPassword`, `SeparateAuthId` and `Certificate`.

So the rule here is not "do not return credentials". It is **never fetch
them**, and it is enforced in `transport.go` rather than remembered at each
call site:

- every read must carry a `$select`. A request without one is refused before
  it leaves the process;
- every name in a `$select`, a nested `$select` inside `$expand`, a `$filter`
  and an `$orderby` is checked against `refusedFields` -- the list above -- and
  against a set of fragments (`password`, `secret`, `provision`, `link`,
  `token`, `key`, `pin`) so a field added in a later build is refused by the
  shape of its name rather than waited for;
- every expanded navigation property must carry its own `$select`, because
  `$expand=Phones` without one returns each handset's provisioning link;
- `SipDevices` is not on the allow-list at all. There is no projection of it
  worth having.

A field that is never fetched cannot be logged, cached, returned or exported by
some later mistake. That is the guarantee, and it does not depend on anybody
remembering.

## The read-only guarantee

An allow-list of paths, not a method check. `GET` only would cover the
read-only half; it would not cover `GET /xapi/v1/SipDevices`. So a request is
refused unless its method and its path are both named in `allowed`, and the
one `POST` permitted is the sign-in. Adding a tool that reaches a new endpoint
means naming it there, in front of the comment explaining why the list is
closed.

Redirects are not followed, and a request to any host but the configured one is
refused. Either could carry the bearer token -- a credential for the whole
PBX -- somewhere the operator never named.

## Signing in

There is no API key. The extension's web-client password is exchanged at
`POST /webclient/api/Login/GetAccessToken` for a bearer token:

```json
{"Status":"AuthSuccess","Token":{"access_token":"…","expires_in":3600,"token_type":"Bearer","refresh_token":"…"}}
```

The token is what travels on every read. The password crosses the network once
per token and appears nowhere else; the plugin's own `Config` has it blanked
after construction so a dump of the config cannot carry it.

**How long the token lasts is not a constant, and assuming it was cost a
sign-in per request.** Most builds answer `expires_in: 3600`. Some answer
**60**, and the client used to give a token up a flat minute before its expiry
-- which for a sixty-second token is the whole of it. Every held token was born
expired, so every single read signed in first: the password on the wire each
time, the best part of a second added to every call, and a burst of reads
walking straight into the anti-hacking count that exists to stop exactly that
pattern. `marginFor` now gives up at most half a token's life, so a short token
is still worth holding for part of it. The fix is not to trust the number less
but to stop assuming its size.

Three things about the sign-in are worth knowing:

- a wrong password is a **401**. A right password on an extension that needs a
  second factor is a **200** with `Status` not `AuthSuccess` and no token. The
  client tells them apart, because the fix is different;
- 3CX counts failed sign-ins against its anti-hacking protection. The client
  signs in under a mutex, so two cold tool calls arriving together cost one
  sign-in rather than two, and a refused credential is reported rather than
  retried;
- the PBX invalidates every token when it restarts or when the extension's
  password changes. A 401 on a read is answered by one fresh sign-in; a second
  401 is reported as a credential problem.

The extension needs the **System Owner** role. A normal extension signs in
perfectly well and is refused every listing with a 403, so the on-demand check
lists one extension after signing in: a wrong address, a wrong password and a
missing role are then three different sentences rather than one failure inside
the first tool call.

**A gateway status is not the address being wrong.** A 502, 503 or 504 is the
phone system's own front end giving up on its back end, and 3CX answers it with
an HTML error page. Read through the generic summary that becomes "the response
was an HTML page rather than the API's JSON -- the address may be reaching a web
server, a proxy or a sign-in page", which is the right sentence for a
misconfigured host and badly wrong for a query that is merely too wide. They are
told apart, because the first calls for fixing the address and the second for
asking again for less.

## OData, as 3CX speaks it

`$top` above 100 is a 400 naming the limit. Everything that can return more is
paged at 100 with `$skip`.

**`$count=true` is asked for only where the answer reports a total.** It makes
the phone system count the whole collection before it answers the first page,
and on `CallHistoryView` -- every leg of every call the system has handled --
that count is most of what the request costs. Asking for it on every listing is
what made a search of one extension's calls time out on a large site while the
same search on a small one returned in a second. Two listings report a total
and ask for one (`list_extensions`, `search_directory`); the rest use `list`,
which asks for none. What that costs is the certainty in the truncation note: a
counted listing says the phone system holds more, an uncounted one says it *may*
hold more, because fifty asked for and fifty returned is as likely to be all of
them. A count the PBX volunteers anyway is still read, and the note is exact
again when it does.

Targeted reads stay targeted. One extension is `$filter=Number eq '...'` with
`$top=1` rather than a walk; a call history search pushes the extension, the
number, the day window and answered-or-not upstream; and the department names
an extension listing needs are read with `Id,Name,Number,IsDefault` rather than
the whole group record, whose `Hours` carries every opening period of every
department.

**How long to wait is a setting.** Thirty seconds by default, five to three
hundred on the Plugins page, because a large installation answering a wide
question genuinely takes longer than the default and the alternative was
editing a constant. A request that runs out says so as a timeout, names the
wait, and says both halves of the fix: narrow the question, or raise the
setting.

`$select` is accepted on every collection and singleton tried, including
`Defs/TimeZones`, `LicenseStatus` and `Groups`. (An earlier integration
recorded `Groups` refusing a `$select` of two properties; on 20.0.9 it does
not.)

`$search` works on `Users` and `EventLogs`, and takes exactly one term: a
word, or a quoted phrase. `"SIP trunk"` is answered; `"SIP" AND "trunk"`,
`OR`, `NOT`, parentheses and two terms side by side are each refused with
"Invalid search Term", so `search_events` sends the caller's whole text as
one phrase. `$filter` with `contains()`, `eq`
on strings and booleans, and `eq` on an enum written as a plain string
(`Type eq 'Error'`, `Type eq 'Queue'`) all work.

**`CallHistoryView` refuses a timestamp comparison.** `SegmentStartTime ge
2026-09-01T00:00:00Z` -- the literal OData specifies, in every spelling tried,
with and without a `cast` -- is a bare 500 with an empty body, while the same
comparison on `EventLogs.TimeGenerated` works. The date functions do work on
the view: `date(SegmentStartTime) ge 2026-09-01`, and `year()`, `month()`,
`day()` and `hour()`. So a time window on call history is pushed to the PBX at
day granularity with `date()` and the exact bound is applied to what comes
back, which means a narrow window on a busy day fetches that day's calls and
returns fewer rows than the limit.

**Call history is read from `ReportCallLogData/Pbx.GetCallLogData(...)`.** 3CX
moved call records to a single table in Update 6, and `CallHistoryView` appears
not to have followed: over five weeks of logs, 15 of 20 systems never returned
a row from it, and one large site returned an empty list 35 times out of 35
answers. 3CX's published spec (20.0.10) has the report as a function bound to
the entity set, with eleven required parameters; without the function name it
is a 404. The view is read only where the report is a 404, and the answer says
so (`read_from`, `note`).

The report is asked for in slices, starting at an hour, because the phone system
cuts any request off at sixty seconds. `next_cursor` continues a search.

Measured on a large 20.0.8 system:

- A `$select` is a bare 500, so this is the one read without one. The guard
  allows that for this path only; the row struct drops the recording address.
- Empty time-of-day filters are a 200 with no rows, whatever the window.
- **`$top` and `$skip` are applied before `$filter`.** An hour with 480 outbound
  rows answered 18 with `$top=100` and 480 with no `$top`. `$count` counts the
  page, not the window. `$orderby` sorts only the page, too. So a slice is
  read whole, and limited here.
- An unfiltered hour paged at 100 gave 2,896 distinct rows, the same as one
  unlimited read and its count.

Not confirmed: whether the period bounds are inclusive, and what the integer
parameters mean other than 0. Read on one build only.

A property that is null is **omitted** from the response rather than sent as
`null`. `TimeZoneId` on a group that has none, `Language` on an extension that
inherits the system's -- neither key appears. Decoding into a struct handles
this; code that ranged over a `map[string]any` and expected every selected key
would not.

**A property one build has and another does not takes the whole read with it.**
3CX refuses the entire query when a `$select` names a property the type does not
carry -- not that field, the query. So a field added in a later build breaks
every read that names it on every older one: a queue projection naming
`ComfortPrompts` answered on a 20.0.9 system and refused all nineteen queues on
a 20.0.8 one, with `Could not find a property named 'ComfortPrompts' on type
'Pbx.Queue'` and HTTP 400.

`readWithout` handles it by asking rather than by guessing from a version
number: the read is made, and a refusal naming a property drops that one and is
tried again. What the build does not carry is remembered per phone system, so
the refused request is paid once rather than on every call, and the answer names
the dropped fields in `unavailable` -- because a queue reported with no comfort
prompt *because the build cannot say* is not a queue with no comfort prompt.
Only a small core is never dropped (`Id`, `Number`, `Name`); dropping fields
until an error goes away is how a read quietly stops answering the question it
was asked.

A version number would have been the obvious alternative and is the wrong one:
it needs a table of which build introduced which field, that table is wrong the
moment 3CX ships a build nobody here has seen, and the phone system already
knows the answer.

## Where the answer actually is

**A trunk has no name.** The name and the host belong to the `Gateway` complex
value it carries. Selecting `Gateway` returns the whole value, which has the
provider's name, host, port and type and nothing secret.

**A department is a `Group`.** Office hours, holidays and the time zone hang
off it, the default one is `IsDefault`, and an extension's department is the
group named by its `PrimaryGroupId` -- or, in full, the first entry in its
`Groups` membership, whose `Rights.RoleName` is the role.

**Forwarding is per status profile, and a profile has one of two shapes.**
`AvailableRoute` -- no answer, busy, not registered, each split internal and
external -- for a profile that means "at my desk"; `AwayRoute` -- internal and
external, each with an "outside office hours too" flag -- for one that means
"not here". Which shape a profile has is a property of the profile, not its
name: on the system this was built against, Available and Custom 1 carry
`AvailableRoute` while Away, Out of office and Custom 2 carry `AwayRoute`. The
tool reads whichever is non-null.

**The key layout is one string of XML** on the extension, `Blfs`:

```xml
<PhoneDevice><BLFS><BLF ID="29" BLFNo="2" BLFType="BLF" BLFTypeID="0">100</BLF>…</BLFS></PhoneDevice>
```

`BLFNo` is the button's position on the phone and can have gaps -- a key left
at its default is not written out. A queue-login key names its mode in `ID`
(`LOGGEDINQUEUE`) and writes a fixed phrase as its value. A custom speed dial
holds the number and its labels one per line.

**A holiday is six integers and two durations.** `Day`/`Month`/`Year` and the
`…End` three for the span; `Year` is zero on one that repeats. `TimeOfStartDate`
is a duration from midnight -- `PT13H30M` is half past one -- and empty covers
the whole day. They are rendered as `2026-12-25` or `--12-25`, and `13:30`.

**Event log lines are templates.** The record reads `Trunk %1$s has changed
status to %2$s` with the values in `Params`. The tool fills them in; a
placeholder with nothing to fill it is left as it was rather than blanked, so
an incomplete line still looks incomplete.

**The trunk count in `SystemStatus` can exceed the `Trunks` collection.** The
system this was built against reports five trunks and lists three; the other
two are bridges that do not appear as `Pbx.Trunk`. The status tool names the
offline trunks it can see and falls back to "3 of 5 registered" for the rest.

## The support bundle

`GET /xapi/v1/SupportInfo` builds and returns the zip the console's "collect
support info" button produces: several hundred files and tens of megabytes,
holding a week of metrics, the event and audit logs as CSV, every service log
and the packet capture where one was taken. It is not in the OData metadata
and it is a file rather than an entity, so it is the one entry on the
transport's allow-list marked `raw`: no `$select` is required of it, and
nothing else may claim that exemption. It is also the one read that costs the
phone system something -- seconds on a small system, minutes of walking its
own logs on a large one -- which is why it is two tools, rate limited to one
capture every ten minutes, and described to the model as the thing to reach
for last.

`aggregate_support_bundle` starts a collection and returns a job at once,
because a tool call cannot wait minutes. "Capture" is reserved here for the
packet capture -- the job is a *collection*, and it starts no capture. The fetch runs detached with a ten-minute
ceiling of thirty minutes -- the phone system's own build, the download and the
digest all happen inside it -- and the zip is **spooled to a file** under the
data volume rather than
held: bundles from a busy site run to hundreds of megabytes, and the earlier
hundred-megabyte in-memory cap refused them outright. The file is created in
`<storage>/tmp` and unlinked immediately, so the handle stays good, the space
comes back when it closes, and nothing survives the process being killed
mid-download. The ceiling is now a gigabyte of disk, and a bundle past it is
refused with what to do about it, before a byte lands where the phone system
sent a length. It is not spooled to `/tmp`: in the container that is a 16 MB
tmpfs, which is memory, so it would cost exactly what holding it cost.

**This wants disk.** The spool shares the data volume with the database, the
rotating log, the TLS material and whatever a running backup is building, so a
host that collects bundles from large systems should have a gigabyte or two
free there beyond what the database needs. A write that fails says so, names
the directory, and says it is this host rather than the phone system -- the
distinction matters, because the two are fixed in different places.

`get_support_bundle_report` reports where the job got to and, once done, the
digest; a finished digest is kept an hour and reused unless `force` is passed.
A running job says which phase it is in -- `generating` while the phone system
walks its logs, `downloading`, `analysing` -- and how much has landed, because
"still collecting" for four minutes reads the same as a hang. It reports no
estimated finish: 3CX exposes no progress of its own for the build, usually
sends no content length because it writes the zip as it streams it, and an
invented estimate is the number somebody would plan around. Nothing else is
held either -- the digest reads the archive an entry at a time, bounds any one
file at 24 MB, and streams the CSV tables and the capture rather than loading
them.

**It starts no packet capture.** A timed capture is not in the v20 API (see
below), so the pcap is in the bundle only if somebody started one in the
console or one was taken earlier. The tool description says so, because
"aggregate support bundle" reads to a model as though the capture were part of
what it does.

The digest comes from the `supportinfo` package beside the plugin, ported from
an earlier integration: it reads the dozen files that matter and produces the
system's account of itself, 3CX's own health checks, findings with the lines
they were read from, the event log grouped and judged, call quality where the
media server logged it, the packet capture reduced to RTP streams with loss and
jitter and one-way audio called out, service memory growth, throughput, and the
audit log distilled to the handful of edits that changed a setting. The report
tool returns the summary -- system facts, findings, counts -- and one section in
detail on request, each bounded, with the metric series summarised to peak,
average and minimum rather than listed. The zip itself is never returned.

**A timed packet capture is not in the API.** The console can start and stop a
capture by hand and the bundle then carries the pcap, but the v20 OData
metadata declares no action for it: the only capture-adjacent members are
`DownloadEventLogs`, the report functions and the purge actions. Whatever the
console calls is outside `/xapi/v1`. Offering "capture for three minutes"
would mean finding that endpoint by watching the console, and it would be a
write in the sense that matters -- it starts a process on the PBX -- so it
belongs with the mutations when those come, not on the read side.

## Two tickets that leave no other trace

A handset away from the office stops registering, and nothing on the extension
says why: 3CX's anti-hacking protection blacklisted the address it calls from
after a burst of failed registrations, usually its own. A customer says one of
their callers cannot reach them, and the call history shows nothing, because a
call refused by the blocked-caller list is never recorded as having arrived.
Neither is visible from the extension, the trunk or the history, which is why
each of them costs somebody an afternoon.

`list_blocked` answers both: the blocklist with who added each entry and why,
allow entries after the blocks because they explain why one address is fine
while its neighbour is not, and the blocked caller IDs. A phone system that
will not serve the caller list still answers with the addresses, which are the
half usually being looked for.

`list_sbcs` is the same question one level up: whether a whole site is
reachable rather than one extension. It reports SBCs and remote handsets with
whether each is connected now; the entity carries a password and a
provisioning link, and neither is asked for.

`get_extension` reports the emergency location, resolved to the name somebody
gave the place. An extension with none set carries nothing, which is the
finding: its emergency call reports the site's default address wherever the
person actually is.

## Call reports

`aggregate_call_history` reads a window in the background, at most one at a time
per phone system. It writes each leg to a compressed CSV and counts the calls.
`get_call_report` gives progress, totals and one breakdown. For a quarter:

1. `aggregate_call_history` with `customer`, `since` `2026-09-01`, `until`
   `2026-11-30`, `timezone` `America/New_York`, `direction` `outbound`.
2. `get_call_report` until `complete` is true. Read `missing` if it never is.
3. `get_call_report` again with `direction` `outbound` and `group_by` `month`,
   then `department`, then `extension`. When an answer is `truncated`, ask again
   with `offset` set to its `next_offset`.

**Which tool does what.** Tool names start with one of four verbs, so there is no
separate start, status or cancel tool:

| To | Call |
|---|---|
| start a report | `aggregate_call_history` with a window |
| check on it, read totals and breakdowns | `get_call_report` |
| stop it | `aggregate_call_history` with `cancel` set to the job id |
| carry on after a restart or failure | `aggregate_call_history` with `resume` |
| get the CSV | the `download_path` from `get_call_report` |

**Searching versus reporting.** `search_call_history` returns rows to read, and
about 100 fit in one answer, because an answer is capped at 40 KB. Asking for
500 returns about 120 with a `next_cursor`. Pass that back as `cursor`, with the
other arguments unchanged, for the next rows. It is the right tool for "what
happened to this call", not for counting a month: a quarter at a large site is
two million rows. A report counts them on the server instead.

**Missed calls.** Each row of a search is one leg of a call, and the totals on
an answer are `answered_legs` and `unanswered_legs`, not calls. A call into a
ring group of three that one person answered is one answered leg and two
unanswered ones. `missed_only` asks a second question to get past that: of the
calls with an unanswered leg, which did a person answer (an answered leg to an
extension or an outside number, as a call report counts it)? Those calls are
left out. A queue or a greeting answering does not count as a person picking up.
Measured over one busy hour, the unanswered legs were 684 legs in 598 calls,
and the calls nobody answered were 326. On a system old enough to answer from
`CallHistoryView`, there is no id joining the legs of a call, so `missed_only`
can only keep unanswered legs there, and the answer's `note` says so.

**Mid-call cursors.** A `next_cursor` names the last row it handed back, not a
count of rows. The newest slice of a search ends at the present, so legs keep
arriving in it between pages, and a count moved with them.

**Reports and interruptions.** Saving a setting on the Plugins page rebuilds
the plugin, and a running report carries on under the new one, using the
connection it started with. A timeout or a 502, 503 or 504 that comes back
within fifteen seconds is retried with a growing wait. Only a slow failure, or
an answer cut off for size, narrows the batches for the rest of the run, since
the phone system's front end gives up on a slow query at sixty seconds.

**Missing stretches are read again.** A batch that still fails after its
retries is set aside as missing and the report goes on; back-to-back failures
are one stretch. Once the window has been walked, every missing stretch is read
again, by then usually past whatever caused it, and only one that fails a
second time leaves the report `partial`. `resume` on a partial report tries its
missing stretches once more. A call with legs either side of a stretch is
counted from the legs that were read, and taken back out and counted once,
whole, when the stretch is filled -- so totals are never a call too many. The
re-read legs go at the end of the CSV rather than in time order, because the
file is a series of compressed pieces; sort by `start` to put them in place.

**Dates and times.** The same rules apply to searches and reports:

- A date alone (`2026-11-30`) means that whole day, in `timezone`.
- `since` is included. A date in `until` includes that whole day, so the window
  ends at midnight after it. A time in `until` is included to the millisecond.
- `timezone` defaults to UTC. With `America/New_York`, `2026-09-01` to
  `2026-11-30` is `2026-09-01T04:00:00Z` up to, but not including,
  `2026-12-01T05:00:00Z`. Daylight saving is handled, so the November day
  clocks change is 25 hours long.
- A time with `Z` or an offset is taken as written, whatever `timezone` says.
- Each answer gives the window it actually used as `window_from` and
  `window_to`, in UTC, with `window_to` not included.
- A report also groups days, weeks and months in `timezone`.

Batches meet without overlapping, and each one is checked against the phone
system's own count. A leg seen twice is dropped by its `CdrId`.

**Counting.** Legs are grouped by `MainCallHistoryId`. `CallId` is 1 on every
row. Inbound means any inbound leg, so a call forwarded outside is inbound and
also `forwarded_outside`. Answered means a person did: a greeting or a queue does
not count. Outbound means somebody here dialled out. An inbound call forwarded to
an outside number is not outbound.

`direction` when starting a report decides which legs go in the CSV. In
`get_call_report` it decides which calls the totals and breakdowns count, and
the answer's `counting` field says which. Without it, every call counts.

Totals count calls. `legs` gives the number of rows behind them. Unanswered is
calls minus answered. `avg_talk_seconds` is talk time divided by answered calls.
`avg_calls_per_day` counts every day in the window, including quiet ones, and
`avg_calls_per_weekday` counts Monday to Friday. `change_percent` on a month
compares it with the month before, when both are whole months. A call under way at
either end of the window is counted on the legs inside it. An extension's
department is the one it has now. A call nobody can be matched to is `unmapped`.

**Location and region.** The call log records neither, so neither is guessed:

- `location` is the department each extension is in now. Many sites name a
  department after its office, but nothing checks that against an address.
  The answer's `basis` field says so.
- `region` adds up the department totals using the phone system's Regions
  list, from the Customers table. A department the list leaves out counts as
  `unmapped`. With no list, `region` is refused, and the message says how to
  add one. The list is read when a report is read, so a list added later
  applies to reports already built.
- Outbound rule is refused. A rule says how a call left, not where the caller
  sits.

3CX also has a 911 location for each extension (`EmergencyLocationId`). One
large site checked had none set on any of its 2,462 extensions, so it is not
used.

**Files.** In `tmp/call-reports/` on the data volume, mode 0600, never backed up,
deleted after `report_days` (3 by default). Downloaded at `download_path` on the
dashboard's address by anybody who may use the instance; each download is logged.
They hold call records, so an instance's access list is who can read them.

**New tools not showing in ChatGPT.** ChatGPT saves a connector's tool list
when the connector is added and keeps using that copy. After an update that adds
tools or inputs, the old copy is missing them, and ChatGPT cannot pass inputs it
has never seen, such as `cursor`. Calls still reach the new code, so answers can
include fields like `next_cursor` that ChatGPT has no way to send back. mcpd sends
every connection the current list, so nothing needs to change on this host.
In ChatGPT, open the connector's settings and refresh it. If there is no refresh
option, remove the connector and add it again. To check, ask ChatGPT which
inputs `search_call_history` takes: the list should include `cursor`,
`direction` and `timezone`.

**Interrupted.** Progress is saved after every batch. A restart leaves a report
`interrupted`; `resume` goes on with it, and with a `partial` one, whose missing
stretches it reads again. Nothing resumes on its own, because
starting mcpd must not sign in to a phone system.

**Going back.** No migration and no stored setting changes meaning, so the
previous image runs against the same data. It ignores `tmp/call-reports/`, which
can then be deleted by hand.

## What the API does not offer

Worth writing down, because each looked available and is not. The **audit
log** (`/AuditLog`) and the **activity log** (`/ActivityLog`) answer 404 on
20.0.9, so "who changed this setting" is only reachable through the support
bundle, which carries the audit table as CSV. The **update** functions
(`GetUpdates`, `GetUpdateSettings`, `HasDebianUpgrade`) 404 too. The queue
and agent reports were recorded as 404 on 20.0.9. The call log report was too, and its
example call left out the function name, so the rest are worth retrying. `Firewall` answers, with nothing
in it but two booleans and an HTML blob.

The **audio** entities are there but thinner than the console suggests, and
the shape decides how the tools are written. There is **no single-entity path**
for `Queues`, `CustomPrompts` or `PromptSets` -- the schema describes the
collections and nothing under them -- so one queue is fetched with
`$filter=Number eq '800'` rather than by key. A `CustomPrompt` carries
`Filename`, `DisplayName`, `PromptType` and `CanBeDeleted` and **no id of its
own**, so a file is referred to everywhere by its name; `list_music_on_hold`
reports a position in the listing and says that is what it is. There is **no
per-file enabled state** either: whether a file is in use is only knowable from
what names it, which is the question `search_audio_usage` exists to answer.
`CustomPrompt.FileLink` is the URL the file is downloaded from and the
transport refuses it by name, so it is never asked for.

A queue's own music is `OnHoldFile`, not `MusicOnHold` -- that one is the
system singleton at `/MusicOnHoldSettings`, which holds ten slots as
`MusicOnHold` and `MusicOnHold1` through `MusicOnHold9`. A queue that sets no
`OnHoldFile` plays the system's, so `get_queue` reads both and says which of
the two a caller is actually hearing.

## What is cached, and what is never

Nothing. A read tool's result is evidence a model acts on, and on a PBX the
questions are about *now*: is the trunk up, is the handset registered, who is
logged into the queue. A rate limiter (five requests a second by default) keeps
a walk through pages from leaning on a small machine; a cache would trade that
for an answer that had stopped being true. If one is ever added, the department
list and the time zone table are the candidates -- they change when somebody
changes them -- and registration state must never be.

## Testing against a real instance

The unit tests run against a fake PBX that answers the sign-in and a set of
OData paths, and that fails any read reaching it without a `$select`. The
integration tests run against a real one:

```bash
THREECX_TEST_HOST=acme.ny.3cx.us THREECX_TEST_EXTENSION=100 \
THREECX_TEST_PASSWORD=… go test ./internal/plugins/threecx/ -run Integration -v
```

Skipped when the variables are unset. Everything in the OData section above was
found by running them; a stub written from the metadata would have agreed with
the metadata.

To see what the API returns by hand:

```bash
# Sign in. Note the Status field: a second factor is a 200 with no token.
curl -s -X POST https://<pbx>/webclient/api/Login/GetAccessToken \
  -H 'content-type: application/json' \
  -d '{"Username":"100","Password":"…","SecurityCode":""}'

# The schema this version actually serves. swagger.json is not on every build;
# $metadata always is.
curl -s https://<pbx>/xapi/v1/\$metadata -H "authorization: Bearer $TOKEN"

# One extension, with fields named. Never omit $select on Users.
curl -s "https://<pbx>/xapi/v1/Users?\$top=1&\$select=Id,Number,DisplayName" \
  -H "authorization: Bearer $TOKEN"
```

## What is not here, and why

**Writes.** Every one is a change to somebody's production phone system with
their customers' calls on it, and the first version of this integration is
deliberately the half that cannot break anything. When they come they will be
mutations -- planned against live state, diffed for an approver, verified by
re-reading -- and the transport's allow-list will be widened one path at a
time. The paths that would be needed are known: `PATCH Users(id)`,
`POST/DELETE Users`, `PATCH Trunks(id)`, `POST InboundRules`, `POST/DELETE
Holidays`, `PATCH Groups(id)`, and the phone actions under `Users/Pbx.*`.

**Recordings, chat history, contacts.** Call recordings and chat transcripts
are the content of somebody's conversations, and a phonebook is personal data
the business collected for a different purpose. None of them answers a
"phones are down" question, and putting them in front of a model is a decision
an operator should make on purpose, not one an integration should make for
them.

**Other reports.** Only the call log report is read. Its download form and the
queue, agent and extension reports are not on the allow-list.
