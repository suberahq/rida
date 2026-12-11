<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/brand/rida-logo-on-dark.svg">
    <img src="assets/brand/rida-logo.svg" alt="Rida" width="260">
  </picture>
</p>

<p align="center">
  <strong>The AI-native database client: fast, keyboard-first, and safe to hand to an agent.</strong>
</p>

<p align="center">
  <a href="https://github.com/suberahq/rida/actions/workflows/ci.yml"><img src="https://github.com/suberahq/rida/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-0E6BA8" alt="License: Apache-2.0"></a>
  <img src="https://img.shields.io/badge/PostgreSQL-supported-336791" alt="PostgreSQL">
  <img src="https://img.shields.io/badge/MySQL-supported-4479A1" alt="MySQL">
  <img src="https://img.shields.io/badge/MariaDB-supported-003545" alt="MariaDB">
  <img src="https://img.shields.io/badge/ClickHouse-supported-FFCC01" alt="ClickHouse">
  <img src="https://img.shields.io/badge/SQL%20Server-supported-CC2927" alt="SQL Server">
  <img src="https://img.shields.io/badge/Weaviate-supported-00C9A7" alt="Weaviate">
  <img src="https://img.shields.io/badge/MongoDB-supported-47A248" alt="MongoDB">
  <img src="https://img.shields.io/badge/Redis-supported-DC382D" alt="Redis">
  <img src="https://img.shields.io/badge/SQLite-supported-0F80CC" alt="SQLite">
  <img src="https://img.shields.io/badge/macOS%20%C2%B7%20Windows%20%C2%B7%20Linux-desktop-1A1D21" alt="macOS, Windows and Linux">
</p>

<p align="center">
  <img src="docs/screenshots/ask-board.gif" alt="Asked what to keep an eye on in a shop, Ask Rida reads the tables, checks revenue, failed payments and stuck orders with read-only queries, says what is worth watching, and lays out a board; one click creates it, and the board opens with live numbers, a revenue chart, orders by status and best sellers" width="900">
</p>

<p align="center">
  <em>Ask what to keep an eye on. Rida checks your data with read-only
  queries, says what is worth watching, and lays it out as a board you
  create with one click: plain files you own, with live numbers.</em>
</p>

Rida is a desktop database client for people who live in their databases:
developers, data engineers and the people on call. It opens a table in
milliseconds, streams large results without freezing, and keeps your
passwords in the system keychain. Queries you want to keep are plain `.sql`
files you can put in git.

The name: *rida* is Estonian for "row". The logo is a wolf, Estonia's
national animal.

Rida is early. It works with **PostgreSQL**, **MySQL** and **MariaDB**, **ClickHouse**, **SQL Server**, **SQLite**, **MongoDB**, **Redis** and **Weaviate** today. Ask Rida answers
questions about your data with the model you choose, draws what it finds as
charts, and writes the saved queries and boards you keep. Coding agents
reach your databases through Rida over MCP, with reads masked and writes
waiting for your approval. See [what works where](#what-works-where), and
the [roadmap](#roadmap) for what is not built yet.

<p align="center">
  <img src="docs/screenshots/table.png" alt="Rida browsing the orders table, with one row's details and the rows that point at it" width="900">
</p>

## Contents

- [What works where](#what-works-where)
- [Features](#features)
- [Safety by design](#safety-by-design)
- [Getting started](#getting-started)
- [Saved queries are plain files](#saved-queries-are-plain-files)
- [Keyboard shortcuts](#keyboard-shortcuts)
- [How it is built](#how-it-is-built)
- [Roadmap](#roadmap)
- [Contributing](#contributing)
- [License](#license)

## What works where

Rida speaks each database's own language and offers what that database can
do. ✓ works today, **Planned** is on the [roadmap](#roadmap), and — means
the database has no such thing, such as a query plan in Redis.

| | PostgreSQL | MySQL and MariaDB | ClickHouse | SQL Server | SQLite | MongoDB | Redis | Weaviate |
|---|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|
| Browse, filter and query | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Ask Rida, saved queries and boards | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Edit rows, checked first | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Import CSV and Excel | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Health checks | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Edit structure | ✓ | ✓ | ✓ | ✓ | ✓ | Planned | — | Planned |
| Explain a query | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | — | — |
| Activity and blocking | ✓ | ✓ | ✓ | ✓ | — | ✓ | ✓ | — |
| Backup and restore | ✓ | ✓ | ✓ | Planned | ✓ | ✓ | ✓ | Planned |
| Server log | ✓ | Planned | Planned | Planned | — | Planned | — | — |
| Objects and privileges | ✓ | Planned | Planned | Planned | — | — | — | — |
| Search by meaning | — | — | — | — | — | — | — | ✓ |

Edits and imports run in one transaction on PostgreSQL, MySQL, MariaDB, SQL
Server and SQLite. ClickHouse, MongoDB, Redis and Weaviate write a batch at
a time, so a failure keeps the batches before it; MongoDB, Redis and
Weaviate keep an undo script, and ClickHouse, which cannot tell imported
rows apart, does not. Each database's section under
[Connect](#connect-and-see-which-step-fails) says what differs on it.

The website shows the same table, from `website/src/support.ts`; change
both together.

## Features

### Connect, and see which step fails

<img src="docs/screenshots/connection-test.png" alt="A connection test: the port timed out, and the address is on a private network" width="900">

**Test connection** checks each step on its own: looking up the host name,
opening the port, the TLS handshake and logging in. A failure names the step
and says what to try in plain words, not just "connection refused": a host
on a private network that needs a VPN, a port nothing listens on, a server
that does not offer TLS, a certificate this computer does not trust, a wrong
password, a database that does not exist. Where one setting would fix it,
such as the TLS mode, a button changes it and tests again. If Connect fails,
the test runs by itself.

Choose how a connection uses TLS: when the server offers it (the default),
always, always with the certificate checked, or never. **Paste a URL** fills
in the form from a `postgres://` URL, its `sslmode`, `sslrootcert`,
`sslcert` and `sslkey` included.

Managed databases such as Amazon RDS, Google Cloud SQL and Azure sign their
certificates with their own authority. Choose its file, such as the
provider's CA bundle, as the **CA certificate**: **Verify** then checks the
server's certificate against it, host name included, and **Require** checks
it is signed by it, as libpq's `verify-ca` does. When the test finds a
certificate this computer does not trust, **Choose CA certificate…** picks
the file and tests again. A **Client certificate** and its key are for
servers that ask who connects by certificate. The files stay where they
are; the connection keeps their paths, and backups and restores use them
too.

#### Through an SSH tunnel

<img src="docs/screenshots/ssh-tunnel.png" alt="A connection through an SSH tunnel: the tunnel opens, the database's private name is looked up by the SSH server, and every step passes" width="900">

For a database only reachable through a bastion host, give the SSH server as
`user@host:port` in **SSH tunnel**. Rida logs in with the key you choose, or
the SSH agent and the usual keys in `~/.ssh`, or a password. A key's
passphrase or the password goes to the keychain. The database's host is the
one the SSH server sees, such as a private name or address. It is looked up
there, and TLS still checks the certificate against it.

The connection test opens the tunnel as its first step. The first time,
Rida shows the server's host key fingerprint and connects only once you
trust it. Trusted keys go to Rida's own `known_hosts` file; Rida also reads
`~/.ssh/known_hosts` and never writes to it. A key that changed stops the
connection. Queries, cancelling a query, backups and restores all go
through the tunnel; it closes when you disconnect.

#### An SQLite file

<img src="docs/screenshots/sqlite.png" alt="A new SQLite connection: the engine switched to SQLite, the database file chosen, and the test finding the file and opening it" width="900">

Switch **Engine** to SQLite and choose the database file. There is no host,
login or password, and nothing goes to the keychain. Rida opens the file
where it is, and never makes an empty one by mistake: the test says when
there is no file at the path, it is a folder or it is not a database, and
**Choose the file…** picks another. A new connection takes its name from the
file.

Tables, views, the schema diagram, queries, saved queries, boards, Ask
Rida, history and agents work as they do for PostgreSQL, and so does editing
rows: each change is tried against the file in a transaction that is rolled
back, so a NULL where none is allowed, a duplicate, a broken check or a
customer that does not exist is named before anything is saved, and the
commit takes all the changes or none. **Explain** lists the steps SQLite
takes, in its order, and names a table read whole inside a join or an index
it builds every time, with the index to review; SQLite does not time each
step, so there are no shares. **Structure** renames, adds and drops columns
in place where SQLite can; a new type, default or NOT NULL makes the table
again, as SQLite's documentation lays out, in one transaction: the rows are
copied, the indexes and triggers made again, the AUTOINCREMENT count kept,
and every view that reads the table and every foreign key checked before the
commit. **Import** writes each row into the file in a transaction that is
rolled back first, so SQLite itself names the rows it would refuse; rows
whose primary key or a unique key is already there are skipped or
updated, and the undo script deletes the rows added and puts the updated
ones back.

**Health** shows the file's size, its free pages, its journal and its
tables, with the largest tables by size, indexes included. It checks the
file with `quick_check`, finds rows whose foreign key points at nothing,
and suggests `VACUUM` when a quarter of the file is free pages, `ANALYZE`
when the planner has no statistics, an index for each foreign key of a
large table that has none, and a checkpoint when the write-ahead log has
grown large. Each fix opens in the editor to read first. Activity has
nothing to show for a file in this process, so it is not offered.

**Backup** copies the file with SQLite's own online backup, which needs
no other tools and lets everyone keep reading and writing while it runs,
then reads the copy through with `quick_check`. **Restore** reads a copy
through first, then replaces everything in the file with it in one step,
after you type the file's name: anyone using the file sees it as it was or
as restored, never between.

#### A MySQL server

<img src="docs/screenshots/mysql.png" alt="A MySQL connection open on its orders table, with the tables, views and functions of the database listed beside it" width="900">

Switch **Engine** to MySQL, or paste a `mysql://` URL; the port becomes 3306
and `ssl-mode` in the URL is read as MySQL's own client reads it. The test
asks for TLS the way MySQL does, inside its own greeting, and says in plain
words when a password is wrong, a database is missing, the user may not
connect from this address or the server only takes TLS. SSH tunnels and
client certificates work as they do for PostgreSQL. MariaDB servers connect
the same way.

Each database on the server is a schema in Rida: its tables, views,
functions and procedures are listed, and the schema diagram draws their
foreign keys with each table's size and indexes. Queries, saved queries,
boards, Ask Rida, history, policies and agents work as they do for
PostgreSQL. <kbd>Esc</kbd> kills the running statement on the server and keeps
your session, transaction included, rather than dropping the connection.
Reads that Ask Rida, agents and lookups make run in a read-only transaction
that is rolled back, and refuse a statement that writes a file.
**Structure** shows columns, defaults, enum values, keys, checks, triggers
and the views that read each column; a function's arguments, what it
returns and who it runs as are on its page, and a function that only takes
arguments can be tried read-only.

**Explain** reads MySQL 8's plan as a tree of steps with their costs, or,
for a statement that only reads, runs it read-only to time each step. It
names a whole table read to keep a few rows, with the index to review, and
an estimate far from what was read, with ANALYZE TABLE to refresh it. A
single-table UPDATE or DELETE is planned from what it would examine, so a
policy's cost limit can judge it before it runs. On MariaDB, which writes
its plan as JSON, the steps are read from EXPLAIN FORMAT=JSON, or from
ANALYZE FORMAT=JSON for a statement that only reads, run read-only: sorts,
temporary tables, join buffers, derived tables, unions and subqueries,
with the rows each table read and kept, its time, and how often a
subquery's cache answered. The same findings apply.

**Editing rows** works as it does on PostgreSQL: each change is tried in a
transaction that is rolled back, so a value that does not fit its column,
a duplicate, a broken check or a foreign key to nowhere is named before
you commit, with the cascades and triggers it sets off. The edit runs in
strict mode, so MySQL refuses a value rather than quietly cutting it to
fit. Rows are locked and compared before they change, so an edit never
overwrites someone else's, and every commit comes with an undo script.
Rida does not edit tables kept by MyISAM or another engine that cannot
roll back, and says so when you try.

MySQL commits a change to a table, and anything a procedure does, as it
runs, so a write review tries only INSERT, UPDATE, DELETE and REPLACE first
and rolls them back; for other statements it says that nothing could be
tried before you approve. **Activity** lists MySQL's process list with the
transaction each session holds open, and, from performance_schema, the
InnoDB locks each holds or waits for and the session it waits on; it
stops a statement with KILL QUERY and ends a session with KILL. Without
the PROCESS privilege it shows only your own sessions.

**Health** on MySQL and MariaDB checks every database you can see for long
queries, idle transactions, unused indexes, large tables mostly read by
full scans, AUTO_INCREMENT columns near their type's limit, replication
that has stopped or fallen behind, and connections in use, with the
buffer pool's hit rate above them. Index use comes from
performance_schema and counts since the server started; with it off,
those two checks are skipped.

**Import** works as on PostgreSQL, into InnoDB tables: the check writes
the rows in a transaction that is rolled back, many to a statement, so
the server's own checks, foreign keys and unique indexes judge every row,
and a row's problem is said in plain words. The undo script finds added
rows by their primary key, the server's AUTO_INCREMENT numbers included.

**Edit structure** works as on PostgreSQL, with one difference: MySQL
commits a schema change as it runs, so every change goes into one ALTER
TABLE, which InnoDB makes all at once or not at all. A column restated to
change its type or NOT NULL keeps its collation, comment, AUTO_INCREMENT
and ON UPDATE. Before you apply, Rida says what the change costs: metadata
only (a rename, a default, a new column, a longer VARCHAR or an enum
value added at the end), a rebuild in place that reads and writes wait out
only briefly (NOT NULL), or a copy that blocks writes (a new type).

**Backup** needs no `mysqldump`: Rida writes the database as a script of
MySQL statements itself, over a connection of its own, in one transaction
with a consistent snapshot, as `mysqldump --single-transaction` does, so
people keep working while it runs. Back up the whole database, its views,
triggers, procedures and functions included, or chosen tables, with or
without rows, and leave out the rows of tables such as sessions. Times are
written in UTC, binary data in hex, and who made each view, trigger and
routine (its DEFINER) is left out, so whoever restores it owns it. The
script is read through afterwards to check it is whole. **Restore** runs a
script, Rida's or one from `mysqldump`, statement by statement: into a new
database, which a restore that fails or is stopped removes again, or into
the current one after you type its name. MySQL cannot roll back structure
changes, so a restore into the current database that fails part way keeps
what ran. A script that makes or switches databases itself is refused, so
it cannot change another database than the one you chose.

#### A SQL Server database

Switch **Engine** to SQL Server, or paste a URL such as
`sqlserver://user@host:1433?database=shop`, with a named instance in its
path when there is one. Rida works with SQL Server 2016 and later and with
Azure SQL, logging in with a SQL Server login. Connections are encrypted
when the server can, and the connection test says why a login failed: a
wrong password, a database the login cannot open, a disabled login, an
expired password, or an Azure firewall that does not know this address.

Each schema of the database is listed with its tables, views, functions and
procedures. Values read as SQL Server shows them: decimals to their scale,
times to their precision, bits as 1 and 0, GUIDs as text. A batch runs as
one, so the variables it declares last to its end; its first result set
fills the grid, and what its statements changed adds up in the count. **Structure** shows types,
identities, defaults, computed columns, the values a check allows, indexes
with their included columns and filters, triggers, and the views that read
each column, and **Schema** writes the statements that make each table.
Functions show what they use and what uses them, and can be tried.

Writes are tried first in a transaction that is rolled back, schema changes
included, since SQL Server can roll those back too. SQL Server has no
read-only session, so Rida keeps one itself: Ask Rida, agents, lookups and
read-only policies run only statements that read, inside a transaction that
is always rolled back. **Import** works as on PostgreSQL: values that do
not convert to their column's type are found first, many rows to a query,
then the rows are tried in a transaction that is rolled back. An imported
IDENTITY column is numbered by hand, so every row needs a number.

**Edit structure** works as on PostgreSQL, in one transaction: a column's
default constraint is dropped before the column changes and put back
after, and a changed column keeps its collation. Renames use sp_rename,
which leaves views reading the old name; the plan says which. An index,
check or foreign key on a column must go before its type or NULL can
change, and the plan names them. Windows and Microsoft Entra logins are
not built for SQL Server yet.

**Activity** lists the users' sessions with the statement each runs, or
ran last, what it waits for and who blocks it, how long its transaction is
open, and the locks it holds on this database's tables and rows; it needs
VIEW SERVER STATE to show sessions other than your own. SQL Server stops a
statement only from the session that sent it, so the monitor cannot cancel
another session's statement, and offers only to end the session, with
KILL, which rolls back its transaction.

**Health** on SQL Server checks for long queries, idle transactions,
unused indexes, the indexes the optimizer wanted while planning queries
(with the CREATE INDEX for each, leaving out those another one covers),
IDENTITY columns near their type's limit, a transaction log filling up and
what keeps it from being reused, and connections in use. Index use and
the cache hit rate count since the server started, and need VIEW SERVER
STATE.

**Explain** reads SQL Server's XML showplan as a tree of steps with their
costs, or, for a statement that only reads, runs it in a transaction that
is rolled back to measure each step's rows and time. It shows the indexes
SQL Server says it misses, with the CREATE INDEX to review, a scan that
reads most of a big table to keep a few rows, a sort that spilled to
tempdb, and estimates far from what was read, with UPDATE STATISTICS to
refresh them. Planned without running, parameters are planned as variables
of their types, not for their values. A policy's cost limit judges a write
by its plan; SQL Server's costs are its own units, far smaller than
PostgreSQL's, so set the limit from the costs Explain shows.

**Editing rows** works as it does on PostgreSQL: each change is tried in a
transaction that is rolled back, and the review shows what would fail before
you commit, with the cascades and triggers it sets off. A value that does
not convert to its column's type is found first, since SQL Server ends the
whole transaction on one. Rows are locked and compared before they change,
so an edit never overwrites someone else's. Identity columns are numbered
by the database, and undoing a delete puts the row back with its number.
Binary data is written as `\x` and hex digits, as the grid shows it.

#### A MongoDB database

Switch **Engine** to MongoDB, or paste a URL such as
`mongodb://user@host:27017/shop`. For MongoDB Atlas, enter the cluster's
host, such as `cluster0.abcde.mongodb.net`: Rida finds its servers through
its DNS record, as `mongodb+srv://` URLs do, and the connection test checks
one of them. A login is looked for in the database, then in `admin`, unless
the URL names `authSource`. The connection test says when a password is
wrong or a login may not read the database.

Collections and views are listed as tables, with how many documents each
holds. MongoDB has no fixed columns, so Rida reads a sample of documents:
their top-level fields become columns, `_id` first, and nested documents
and arrays show as JSON. The grid's filters and sorting become a find, and
each value takes the type its field holds, so `42` compares as a number
and an `_id` as an ObjectId. **Structure** shows the fields with their
types, the indexes with their filters, the values a `$jsonSchema`
validator allows and the views on the collection; **Schema** shows the
statements that make each collection and its indexes, with sizes and how
often each index is read.

Statements are written as in mongosh, one at a time:

```js
db.orders.find({status: "paid", total: {$gt: 100}}).sort({at: -1}).limit(20)
db.orders.aggregate([{$group: {_id: "$status", n: {$sum: 1}}}])
db.orders.updateMany({status: "pending"}, {$set: {status: "cancelled"}})
```

Rida reads them rather than running JavaScript: literals, `ObjectId()`,
`ISODate()`, `NumberDecimal()` and regular expressions work, variables and
functions do not. Policies read what a statement does from its method, so
finds and aggregations are reads, and an `updateMany` or `deleteMany` with
an empty filter counts as a write without WHERE. MongoDB cannot try a
write first and roll it back, so writes run as reviewed. Read-only
sessions and Ask Rida refuse any statement that writes, and an agent's
writes wait for your approval.

**Activity** lists the server's operations from `$currentOp`: each
client's user, program, address and database, what it is running as
JSON, for how long, and whether it waits for a lock; and on a replica
set, sessions idle inside a transaction. Without the inprog privilege it
shows the login's own. **Cancel statement** stops an operation with
killOp; **End session** runs killSessions, which also aborts its
transaction. MongoDB cannot close another client's connection. **Health**
shows the size of the database's collections and indexes, the cache hit
rate, connections and the largest collections, and checks long-running
operations, idle transactions, indexes no query has used (with a script
of `dropIndex` calls to review), large collections read whole, the
replica set's members and lag, and changes waiting in the cache.

**Explain** plans finds, aggregations, counts, distinct, updates and
deletes with the explain command, and runs one that reads to measure it.
Each stage says what it does: a collection scan, an index scan with its
bounds, a fetch, a sort in memory, a lookup; measured, what it returned
and what it read and dropped. Updates and deletes are planned without
running. The plan check points out large collections read whole for a
filter, large sorts done in memory, and index scans that leave most
documents read for nothing, each with a `createIndex` to review that puts
the fields matched exactly first, then the sort, then ranges.

**Editing documents in the grid** changes a document's top-level fields,
adds documents and deletes them. A value goes back as the type its field
holds in that document, or in the collection's sample when the document
lacks it: a number stays a long or a decimal, an ObjectId and a date stay
themselves, and embedded documents and arrays are written as Extended
JSON. A new document without an `_id` gets an ObjectId. Each change
applies only while the document still holds what Rida read, and the
review shows each as the mongosh statement it runs, with an undo script
that puts the documents back. MongoDB changes documents one at a time
without a transaction, so a commit that fails part way keeps the changes
before it, and says so. A document's `_id`, binary data and regular
expressions are not changed from the grid.

**Import** adds each row of a CSV or Excel file as a document. Values take
the types their fields hold in the collection's sample, a field it lacks
takes text, and an empty value leaves the field out. Rows whose `_id`, or
the fields of a unique index, match a document already there are skipped
or update it. Documents go in a thousand at a time without a transaction:
one another session added meanwhile is a conflict, a batch that fails
keeps the documents before it, and the undo script deletes the documents
added and puts updated fields back.

**Backup** needs no `mongodump`: Rida writes the database, or chosen
collections, with or without their documents, as a script of mongosh
statements, a `.js` file: each collection dropped and made again with its
own options (capped, validator, time series and the rest), its documents
inserted, then its indexes with every option, and the views last, after
the views they are on. Values keep their BSON types, written as
`NumberLong`, `NumberDecimal`, `ISODate`, `UUID`, `BinData`, `Timestamp`
and the rest, so a document restores byte for byte. Each collection is
read as it is when Rida reaches it; there is no one snapshot of the whole
database. **Restore** runs the script into a new database, removed again
if the restore fails or is stopped, or into the current one after you
type its name. A script that drops the database or runs other commands is
refused.

#### A Redis database

Switch **Engine** to Redis, or paste a URL such as `redis://host:6379/0`;
`rediss://` and servers that take TLS work too. Leave **User** empty to log
in as the default user, or fill it in for an ACL user; **Database** is the
database's number, 0 when empty. The command line reads the password from
`REDISCLI_AUTH`, as `redis-cli` does. The connection test says when the
password is wrong or missing, or the database does not exist.

Redis keeps keys, not tables, so Rida groups them by the pattern of their
names: parts between colons that look like an ID become `*`, so
`customer:42` is a row of the table `customer:*`, and `customer:42:tags`
of `customer:*:tags`. Each table lists how many keys it holds. Its columns
are `key`, `type` and `ttl`, then the fields of its hashes and of the JSON
in its strings and JSON documents, read from a sample of keys; lists, sets,
sorted sets and streams show their length and first items. Rows come in
the order of their keys, `customer:2` before `customer:10`. Filters and
sorting in the grid read up to 10,000 keys and compare each value as a
number when it is one. **Schema** shows each table's keys and the memory a
sample of them takes.

Commands are written as in `redis-cli`, one a line:

```
HGETALL customer:42
SCAN 0 MATCH order:* COUNT 100
ZREVRANGE leaderboard 0 9 WITHSCORES
BROWSE "order:*" FIELDS "status" "total" WHERE "status" = "paid" SORT "total" DESC LIMIT 20
```

`BROWSE` is Rida's own: it reads a table's keys as rows, as the grid does,
and only reads. Policies know which commands read, write, delete or change
the whole database, such as `FLUSHDB`; a command they do not know counts as
a call that may change anything. Redis cannot try a write first and roll
it back, so writes run as reviewed, and read-only sessions and Ask Rida
refuse any command that is not a read. `SELECT`, `MULTI` and `SUBSCRIBE`
are refused: each connection stays on its database and runs one command
at a time.

**Activity** lists the server's clients with their user, name, address,
database and last command, by name only, never its values: blocked in
BLPOP or XREAD, inside MULTI, subscribed or idle. **Cancel statement**
ends a blocked command with CLIENT UNBLOCK, the only kind Redis can stop;
**End session** closes the client. **Health** shows memory in use, the
key hit rate and the key patterns taking the most memory, and checks
memory against maxmemory and what happens at the limit, evicted keys,
whether data is saved to disk and the last save worked, fragmentation,
the last hour's slow log, replication, and clients against maxclients.

**Editing keys in the grid** changes a string's value, a hash's fields,
the top-level fields of a JSON value (numbers stay numbers, and the
fields keep their order), a RedisJSON document, the items of a list, set
or sorted set short enough to show whole, and a key's TTL; it adds keys
of those types and deletes keys of any type. Each change runs as one
script that first compares the key's DUMP with the one Rida read, so an
edit never overwrites someone else's, and the review shows the commands
it runs. The undo script RESTOREs each key from that DUMP, exactly as it
was. Redis has no transaction across keys, so a commit that fails part
way keeps the changes before it, and says so. Keys over 4 MB serialized
are changed with commands. Import is not built for Redis yet.

**Importing** a file adds a key for each row to a table, as the grid adds
one: a hash's fields, a JSON document's fields or a whole value, and a TTL
in seconds. The key column takes the whole name, or for a pattern with one
`*` just the part it stands for, so `42` in `customer:*` is
`customer:42`. New keys take the type the table's keys have. A key already
there is skipped or updated, and each key is written by a script that
first checks it is as read, so a key another client wrote meanwhile is a
conflict, not lost. Redis has no transactions across keys: a failure keeps
the keys before it, and the undo script deletes the keys added and
restores updated ones.

**Backup** writes the database's keys, or those of chosen patterns, as a
script of commands, one a line as redis-cli takes them: for each key, DEL
and the commands that make it again, with its expiry as an absolute time.
Strings, hashes, lists, sets, sorted sets, streams and JSON values are
written as readable commands; a module's other types, such as a time
series, as DUMP payloads for RESTORE, which restore only into the same
Redis version or a newer one. Redis has no snapshot to read from, so keys
changed while it runs are saved as they are found. **Restore** runs the
script into the current database after you type its name, `db0` for the
first; Redis's databases are fixed, so there is no new one to restore
into. Keys the script holds are replaced, others are left as they are,
and a script that switches or empties databases is refused.

#### A Weaviate server

Switch **Engine** to Weaviate, or paste a URL such as
`weaviate://my-cluster.weaviate.cloud:443`, with the API key in **API key**
or, from the command line, in `WEAVIATE_API_KEY`. Rida speaks Weaviate's
REST and GraphQL API, so it works with your own server and with Weaviate
Cloud. The connection test says when the key is wrong or missing.

Collections are listed as tables under **collections**, with how many
objects each holds. A collection's columns are `_id` and its properties;
a reference shows the ids it points to, and opens the object it names.
Filters and sorting in the grid become Weaviate's own `where` and `sort`,
each value written as its property's type. **Structure** shows the vector
index, its distance and vectorizer, and which properties can be filtered,
searched by keyword or compared as ranges; **Schema** shows each
collection's definition. Weaviate reads a collection with multi-tenancy
one tenant at a time, so each active tenant is its own table, such as
`Note/acme`; cold and offloaded tenants are left out until they are
active.

**By meaning** in the grid's toolbar orders a collection's objects by how
near they are in meaning to a text, with Weaviate's `nearText`; **Find
similar**, in an object's details, orders them by how near they are to
that object, with `nearObject`. The nearest come first, with a `_distance`
column, and filters still pick which objects show. A search by text needs
the collection to have a vectorizer, and Rida says so when it has none; a
collection with named vectors is searched by its first, by name, or by
text its first with a vectorizer. Sorting a column stops ordering by
meaning.

Statements that read are GraphQL queries:

```graphql
{ Get { Article(nearText: {concepts: ["wolves"]}, limit: 5) {
    title writtenBy { ... on Author { name } } _additional { distance } } } }
```

Nested fields become dotted columns, and `_additional` fields become `_id`,
`_distance` and so on. The first collection a query reads fills the grid,
and Aggregate queries are tables too.

Statements that write are REST lines: a method and a path of Weaviate's
REST API, then a JSON body, which may run over the lines below it until
the next method.

```
PATCH /v1/objects/Article/0b9a…-… {"class": "Article", "properties": {"title": "Wolves, again"}}
DELETE /v1/objects/Note/5c1e…-…?tenant=acme
GET /v1/schema/Article
```

GET lines read; the policies read the rest by method and path, so object
writes are writes, `/v1/schema` changes the schema, and backups are
maintenance. Read-only sessions, Ask Rida and agents' reads refuse any
line that writes. Weaviate has no transactions, so writes cannot be tried
first and rolled back, and a review says so before you approve.

**Editing objects in the grid** changes their properties, adds objects
and deletes them, in a tenant's table too. Each value is written as its
property's type, a reference as the ids it points to. A change merges the
properties it sets; clearing one, or changing a reference, replaces the
object whole with its vectors. Weaviate has no conditional writes, so
Rida reads each object again just before changing it and leaves it alone
if it changed since the grid read it. The review shows each change as its
REST line, and the undo script writes each object back whole, vectors
included. A commit that fails part way keeps the changes before it, and
says so.

**Import** adds each row of a CSV or Excel file as an object, into a
tenant's table too, its values written as their properties' types and a
reference as the ids it points to. Objects get vectors only from a
vectorizer. A row with an `_id` already there is skipped or updates the
object; rows with an `_id` go in one at a time, since a batch would
replace an object another session added meanwhile, and rows without one
go in by batch with an id Rida makes. A failure keeps what came before,
and the undo script deletes the objects added and writes updated ones back
whole.

**Health** reads the cluster's nodes and shards. Its figures are the
objects held, how many nodes are healthy, the shards and the objects
waiting to be indexed, with the largest collections and tenants by
objects beside them. The checks find nodes that are down; shards set
read-only, as Weaviate does when the disk fills up, with the REST lines
that set them ready again once space is freed; a long indexing queue,
which slows searches; collections a cluster keeps on one node; and large
collections whose vectors are not compressed. Weaviate has no list of
running queries for Activity, nor query plans for Explain.

#### A ClickHouse server

Switch **Engine** to ClickHouse, or paste a `clickhouse://` URL. Rida speaks
ClickHouse's HTTP interface, which every server and ClickHouse Cloud offer:
port 8123, or 8443 with TLS. Given port 9000, the native protocol's, the test
says which port to use instead. Wrong passwords and missing databases are
named in plain words, and SSH tunnels and client certificates work as they
do elsewhere.

Each database is a schema in Rida, with its tables, views, materialized
views and your SQL functions. Values read as ClickHouse writes them, arrays
and maps included. **Structure** shows each column's type, default and
MATERIALIZED or ALIAS expression, the sorting key, data-skipping indexes,
constraints, the views that read the table, and, as its triggers, the
materialized views that run on every insert. A user who may not read
every system table still sees what they may. Statements of a connection
share a server session, so SET lasts, and <kbd>Esc</kbd> kills the running
statement by its ID without losing the session.

ClickHouse has no transactions, so nothing can be tried first and rolled
back. A write review says so before you approve; a policy whose row, time or
cost limit needs a rollback refuses writes, and says why. Reads for Ask
Rida, agents and lookups run with ClickHouse's own `readonly` setting, which
no statement or SETTINGS clause can turn off; a connection whose policy
keeps you read-only runs every statement that way.

**Explain** lists the steps of a SELECT, and for each table it reads, how
far the partition key, primary key and data-skipping indexes narrow it:
parts and granules kept of those there are, and about how many rows that
is. ClickHouse neither costs nor times its steps, so a SELECT runs,
read-only, to measure the whole: its time, the rows it read and the rows it
returned. The plan check points out a large table read whole while the
statement filters it, and offers a data-skipping index on a filtered column
to review. ClickHouse plans only SELECT.

**Activity** lists the queries running on the server, numbered while they
run, with each one's query ID, user, program, rows read and memory so far;
**Cancel statement** stops one with KILL QUERY. ClickHouse has no
transactions or locks to show, and no sessions to end. **Health** checks
for long-running queries, tables whose busiest partition has so many parts
that inserts slow down, mutations that fail or run for over an hour (with
the KILL MUTATION to review), replicated tables that are read-only or
behind, disks filling up, detached parts, and connections in use, with the
mark cache's hit rate above them.

**Import** checks values with ClickHouse's own conversions, then writes the
rows into a temporary copy of the table, which keeps its constraints and
defaults, and drops it; a batch that fails is split until the rows at
fault are found. A NULL in a column that is not Nullable is a problem, not
a silent default. The rows are written in batches of 5,000, each one block
that is written whole or not at all, and the import lists the materialized
views the rows also reach. ClickHouse cannot tell imported rows from the
rest, so there is no undo script.

**Edit structure** renames, adds, drops and retypes columns and changes
defaults; NOT NULL makes a column's type Nullable or not. Types are
checked by the server and written as it spells them. ClickHouse rewrites
a column's data for a new type in the background, and a value that does
not convert would leave that rewrite stuck and the table unreadable, so
Rida first converts the column's values the same way without keeping
them, and refuses a change that fails or that changes numbers, such as
12.50 becoming 12. The sorting key cannot be renamed or dropped, and the
plan names the indexes and the views, materialized ones included, that a
change breaks. ClickHouse has no transactions: each ALTER TABLE is
checked whole, but one that fails leaves the ones before it made.

**Editing rows** works in MergeTree tables. ClickHouse has no unique keys,
so a change finds its row by the primary key and the values it was read
with, and Rida makes it only when they find one row; two rows alike are
said to be, and left alone. Updates run as ALTER TABLE UPDATE and deletes
as lightweight DELETE, each waiting until done, the undo script's too.
The sorting and partition keys cannot change in a row. Changes run one by
one: a failure keeps the ones before it, which history can undo, and the
review says so. Materialized views see inserts only.

**Backup** needs no `clickhouse-client`: Rida writes the database, or
chosen tables, with or without their rows, as a script of SQL. Each table
is made again from its own definition and filled with the rows as the
server writes them, so every type comes back as it was; DateTime values
read and write in UTC. Views, materialized views (with their rows, when
they keep their own) and dictionaries come last, each after what it reads,
and names lose their database, so the script restores into any database.
A dictionary whose password the server hides cannot be backed up whole;
back up chosen tables instead. ClickHouse has no snapshot, so each table
is read as it is when Rida reaches it, and a large table makes a large
file. **Restore** runs the script into a new database, removed again if
the restore fails or is stopped, or into the current one after you type
its name. A script that names another database or runs other statements
is refused.

### Browse tables without waiting

Open any table, view or function from the sidebar or with <kbd>⌘ K</kbd>.
Rows stream in through a server-side cursor into a virtualized grid, so a
table of millions of rows opens as fast as a small one. Build filters with
AND and OR groups or "in the last 7 days", and see the `WHERE` clause and how
many rows match before you apply them. Sort in the database by clicking a
header (<kbd>Shift</kbd> adds a second sort), with a note when no index
serves the sort. Hide or reorder columns; hidden ones are not fetched. Follow
a foreign key to the row it points at, and see which rows elsewhere point
back here. Copy a row as JSON, or a table's row as an `INSERT`.

### Write and run queries

<img src="docs/screenshots/query.png" alt="A query grouping paid revenue by country, with its results" width="900">

Run with <kbd>⌘ Enter</kbd> and cancel on the server with <kbd>Esc</kbd>.
With text selected, only the selection runs. Explain plans the selection, or
the statement the cursor is in when the editor holds several.
While a statement runs, Rida says what the server is doing with it, such as
waiting for a lock on a table and which process holds it. A
`:name` in a query becomes an input above the results and is sent as a bound
value, never pasted into the SQL.

<img src="docs/screenshots/statements.png" alt="Four statements run together, with a tab for each result: 1 · SELECT · 37 rows, 2 · SELECT · 5 rows, 3 · Error and 4 · Skipped, and under the rows Statement 3 failed, so statement 4 did not run, with Pin this result and Export" width="900">

Several statements run one at a time, each with its own result tab, and
the run stops at the first that fails, is cancelled or is held by the
connection's policy; the tabs say which ran and which did not. **Pin this
result** keeps a result as its own tab after the next run. **Export** saves
the whole result, not only the rows on screen, as CSV or JSON. JSON gives
numbers, booleans and JSON columns their own types, and NULL as null. Browsed
tables export the same way.

### Write, explain and fix SQL with Ask Rida

<img src="docs/screenshots/inline-ask.png" alt="The query editor's Ask Rida bar asking for the top 10 customers by paid revenue in the last 30 days, and the suggested query under it, marked read-only and using orders and customers, with Reject and Accept" width="900">

The **Ask Rida** bar sits above the query editor; <kbd>⌘ I</kbd> puts the
cursor in it. Describe the query you want, and Rida suggests one. It says
whether the suggestion only reads and which tables it uses.
<kbd>Tab</kbd> accepts it into the editor, and **Reject** drops it. Nothing
runs until you run it, and a suggestion that writes still goes through the
connection's policy. **Explain it** says in words what the statement in the
editor does.

The model reads tables' columns, and your team's semantic notes, never
their rows; the card says what was sent, and where. Production connections
use only a model on this computer unless Settings allow otherwise.

<img src="docs/screenshots/did-you-mean.png" alt="A query that failed: column emial does not exist, at line 1, position 12, SQLSTATE 42703, with a card under it asking Did you mean email? customers has a column named email, Fix and run and Fix only buttons, and the line Nothing was changed. The statement was read-only." width="900">

An error says where in the statement it is, by line and position, with its
SQLSTATE. When a statement fails on a misspelled column or table, Rida finds the
closest name in the schema and offers **Fix and run** or **Fix only**. No
model is asked. For any other error, **Fix with Ask Rida** sends the
statement and the error, and the fix comes back as a suggestion to accept
or reject.

### See why a query is slow

<img src="docs/screenshots/plan.png" alt="A query's plan: the scan of orders takes 72% of the time and discards 97.6% of the rows it reads, with an index suggested" width="900">

Press **Explain** to see how the database runs the statement. Each step is
nested under the step that reads its rows, with its share of the time as a
bar, the rows it read and kept, and anything that spilled to disk. The plan
check beside it names the slowest step and what stands out: a full scan
that discards most of what it reads, with the index that would help, or a
row estimate far off, with the `ANALYZE` that fixes it. Fixes open in a
query tab for you to review and run.

A statement that only reads runs, in a read-only transaction, to measure
each step. One that writes is planned without running, and its plan shows
estimates.

### Keep queries you run again

<img src="docs/screenshots/saved.png" alt="Saved queries: folders, tags and a query with its parameters" width="900">

Save a query with a name, description, tags and typed parameters, with
defaults or a list of choices. Find it by name, tag, table or SQL text with
<kbd>⌘ P</kbd>, run it, explain it or open it in the editor. Rida remembers
when each one last ran, and how long it took. Ask Rida can write one for you,
with its parameters, and any query it runs can be saved in two clicks.

### See the whole schema

<img src="docs/screenshots/schema.png" alt="The schema diagram of a shop database, with the orders table selected" width="900">

The schema viewer draws every table and the foreign keys between them. Select
a table to see its rows, its size split into data, indexes and TOAST, its
dead rows and last vacuum, and how often each index is used. Switch to lists
of columns and indexes, or the DDL. Hide tables you don't need, show only the
ones linked to a table, drag cards around, and export the diagram as SVG.

### Every other object, and who may do what

<img src="docs/screenshots/objects.png" alt="The objects page: what the role Rida connects as may do on each table, with a draft for a read-only role" width="900">

**Objects and roles**, in the schema section, lists a schema's views and
materialized views with their definitions, its functions, sequences, enums
and other types, and the database's roles, extensions and schemas. Pick a
role to see what it may do on each table, through its own grants and those
of the roles it belongs to, and copy that as `GRANT` statements. A sequence
running out of numbers is flagged. When Rida connects as a role that can
change data, it offers a read-only role as a draft for you to review and
run.

### Change structure and see what will run

<img src="docs/screenshots/structure.png" alt="The structure editor adding a column, with the ALTER TABLE it will run" width="900">

Rename a column, change its type, default or `NOT NULL`, add columns or drop
them. Before anything runs, Rida shows:

- the exact `ALTER TABLE` statements;
- whether the table will be rewritten, and what lock it takes;
- which views read the table, and anything that may fail.

It asks the server how each type converts rather than guessing. Changes run
in one transaction, so all of them apply or none do. If another session holds
the table, Rida gives up after a few seconds instead of queueing behind it.
On a production connection it runs as a query would, after one more click
on the red **Apply**, and every change applied is kept in History. To review
it elsewhere instead, save it as a migration file: the dialog opens in the
connection's own folder, `~/rida/migrations/<connection>`.

### Boards

<img src="docs/screenshots/boards.png" alt="The Shop overview board: four numbers compared with the period before, revenue by day as a line, top customers, unpaid orders as a table and orders by status as bars, with shared parameters above" width="900">

A board shows saved queries side by side, under **Boards**. Each tile is a
saved query, run in a read-only transaction and shown from the shape of its
rows: one value as a number (a second column is the value before, to
compare with), dates and values as a line, a few labels and values as bars
or a ranked list, and anything else as a table. Each number column after the
label is its own series, up to eight, so `day, started, completed` draws two
lines; `day, status, count` draws a line or a bar for each status. Several
series get a legend, and hover lists every value at a point. Parameters with the same
name are filled once above the tiles, and the board runs again every few
minutes while it is shown. A tile can carry an alert limit, and say that
lower is better, as for a refund rate.

Boards are plain files, a folder per connection in `~/rida/boards`, so they
are shared and reviewed like the queries. Renaming or moving a saved query
updates the boards that show it. A board is shown only on its connection,
and its tiles are that connection's saved queries.

```yaml
name: Shop overview
connection: shop-prod
refresh: 5m
params:
  days: "30"
tiles:
  - query: paid-revenue.sql
    prefix: €
  - query: unpaid-count.sql
    alert_above: 25
  - query: revenue-by-day.sql
    show: line
    size: large
```

### Edit rows, and see what fails before it runs

<img src="docs/screenshots/rows.png" alt="The row editor: a changed total breaks a check constraint, caught before anything is sent" width="900">

Pick a row and press <kbd>E</kbd>, or add a new one. Each field edits by its
type: a list for an enum or a check such as `status IN (…)`, `NULL` as a
choice, JSON you can format, a timestamp you can set to now. Beside the
fields, Rida shows the `UPDATE` it will run and checks it against the
database first: values that do not fit their type, broken check constraints,
foreign keys that point nowhere, and rows elsewhere that would stop a delete.
It names the triggers that fire and what a cascade takes with it.

To change many rows at once, select them with <kbd>Shift</kbd> or <kbd>⌘</kbd>
click (or <kbd>⌘ A</kbd>) and press <kbd>⌘ E</kbd>: set one column to one value,
optionally only where it holds some value now. Selected rows can also be
deleted or duplicated together. Checking hundreds of changes takes a few
queries, not a few per row.

Edits wait as pending changes, marked in the grid, until you review them and
commit them, in one transaction where the database has transactions (see
[what works where](#what-works-where)). A commit saves nothing if someone else
changed one of the rows since you read it, and it can save an undo script.
On a production connection the review asks you to type the connection's name
before it commits.

<img src="docs/screenshots/production-commit.png" alt="Reviewing a delete on a production connection: the commit waits for the connection's name to be typed" width="900">

### Undo a commit, and see a row's history

<img src="docs/screenshots/undo-commit.png" alt="Undoing a change to four orders: three go back to how they were, and one changed again since is skipped" width="900">

Rida keeps the rows each commit changed, as the database stored them. Pick
the commit in History and choose **Undo…** to see every row as it is now
and what it goes back to. A row someone changed again since is left alone
and marked as skipped, so an undo never overwrites newer work. The rest go
back in one transaction, as a new commit you can undo too, and on production
only once you type the connection's name.

<img src="docs/screenshots/row-history.png" alt="The History tab of an order's details: two changes committed in Rida, with each column's old and new value" width="900">

A row's details have a **History** tab listing the changes committed to it
in Rida, newest first, with each column's old and new value. Changes made
outside Rida are not known; for those the database needs its own audit
trigger. The kept rows stay on your computer, beside the connection's query
history, and clearing its history clears them too. A commit is only undone
on the connection it was made on.

### Open a cell in the viewer that fits it

<img src="docs/screenshots/cells.png" alt="A jsonb cell opened as a tree, with the picked value's path as SQL" width="900">

Move to a cell with the arrow keys and press <kbd>Space</kbd>, or double-click
it. JSON opens as text you can format or as a tree; pick a value and copy its
path as SQL, such as `metadata->'utm'->>'campaign'`. Long text shows its line
and character count and any trailing spaces. Arrays become items you can
remove and add. Binary values say what they look like (a PDF, a PNG, text),
show images, save to a file and can be replaced from one. A foreign key
searches the table it points at, by its text columns, so you can pick the
customer by name rather than remember an id. Apply stages the new value with
the row's other pending changes.

### Import from CSV and Excel

<img src="docs/screenshots/import.png" alt="Importing a workbook into customers: columns matched to the table, with checks on every row" width="900">

Press **Import** on a table, then choose, drop or paste a file: CSV, TSV or
text in any common delimiter and encoding, or an `.xlsx` workbook. Rida
finds the header below title lines, reads dates such as `01.12.2026` and
numbers such as `1,204.10`, and matches the file's columns to the table's.
Before anything is written it checks every row: types, required values,
check constraints, foreign keys, keys repeated in the file and keys already
in the table, which you can skip, update or stop on. The rows go in one
transaction, or a transaction per batch (on ClickHouse, which has no
transactions, in batches), and afterwards you can save an undo script and the skipped rows
with the reason for each. Files are read on your computer.

### Check the database's health

<img src="docs/screenshots/health.png" alt="Health: database size, connections, cache hit rate and oldest transaction, then eleven checks with a long query, bloat, a sequence near its limit and an invalid index found" width="900">

**Health** runs fixed checks against the database's statistics. On
PostgreSQL there are eleven: long
queries, transactions left idle, unused and missing indexes, dead rows,
tables due a vacuum, transaction ID wraparound, sequences near their limit,
invalid indexes, replication lag and stale slots, and connections in use.
MySQL, SQL Server and ClickHouse have checks of their own, listed under
each engine. Each says pass, warning or fail and why, in plain words. Expand one to see
what it found and what it measures; where there is something to do, it
offers the SQL to review in a query tab, the tables to open, or the activity
monitor. Nothing runs by itself. A check that cannot tell yet, such as
unused indexes when the statistics are under a week old, says so and is
skipped. Above the checks: the database's size and how it changed this week,
connections in use, the cache hit rate and the oldest open transaction;
beside them, the largest tables with their indexes. **Ask Rida to
summarize** hands the results to Ask Rida, never any rows; Rida's checks
decide what passes, the AI only explains. The checks run on the monitor's
own connection, with short lock and statement timeouts.

### See what the server is doing

<img src="docs/screenshots/activity.png" alt="The activity monitor: a session left idle in a transaction holds a row that two others wait for" width="900">

**Activity**, opened from Health (or in its place, on an engine without
health checks), lists the server's sessions every two seconds, the ones causing
trouble first: a session blocking others, sessions waiting for a lock, and
transactions left open. Pick one to see its statement, the locks it holds
and who it blocks, then cancel its statement or end the session. Ending a
session on production asks you to type its number first. The monitor uses a
connection of its own, so it answers while a query in Rida is still running.

### Every statement, remembered

<img src="docs/screenshots/history.png" alt="Query history filtered to today, with one statement's details" width="900">

Rida records every statement you run: when it ran, how long it took and how
many rows it touched. Each connection has its own history, since a
statement written for one database may not run on another: History lists
the statements of the connection you have open. Filter by day, result or
writes only, and open any statement again. History stays on your computer. Parameter values are never recorded, and passwords in SQL are
masked.

### Back up a database

**Back up…** in the connection menu, or Backup in the command bar, takes a
backup. An SQLite file is copied by SQLite itself, as
[above](#an-sqlite-file), and Rida writes a MySQL, ClickHouse, MongoDB or
Redis database as a script itself, as above for [MySQL](#a-mysql-server),
[ClickHouse](#a-clickhouse-server), [MongoDB](#a-mongodb-database) and
[Redis](#a-redis-database); the rest of this section is
PostgreSQL's, which uses the `pg_dump` installed on your computer. Back up the whole
database, chosen tables, or the structure alone. Leave out the rows of
tables such as sessions, and save the roles beside it, without passwords.
Before it starts you see the exact command, the database's size, the free
space where the backup goes, and, once there is an earlier backup to go
by, an estimate of the file's size and time. Backups go to the
connection's own folder, `~/rida/backups/<connection>`. The backup is read
back when it finishes, and the backups already taken are listed with their
size and whether they passed. The password reaches `pg_dump` through its
environment, never its command line, so the command you copy has none.
Rida looks for `pg_dump` on your PATH and where installers put it; set
`RIDA_PG_BIN` to use another. It must be at least as new as the server.

### Restore a backup

**Restore…** beside a backup, or in the connection menu, restores it with
`pg_restore`, or `psql` for a SQL script. Before anything runs Rida reads
the archive and checks it against the server: the versions, the roles it
names, the extensions it needs, and the schemas a backup of chosen tables
lacks, which it makes first. It lists the tables with their rows and sizes
from when the backup was taken. Leave tables out, and the views, keys and
grants that need them are left out too.

- **Into a new database**, the default, nothing that exists is touched. A
  restore that fails or is stopped drops the database it made. Once it is
  done, add it as a connection to look inside and compare.
- **Into the current database**, you type its name first. It replaces the
  tables that are there in one transaction, so if anything fails, nothing
  changes. Views and foreign keys outside the backup that need those tables
  would stop it, so Rida lists them before you start.

As with backups, the password goes through the environment, the command you
see and copy has none, and every restore is recorded in History.

### Ask Rida

<img src="docs/screenshots/ask-results.png" alt="Ask Rida answering how paid revenue moved by week: the query it ran, with its SQL colored and a Copy button, and its 13 rows drawn as a line" width="900">

Press **Ask Rida** and ask about your data, or describe a change. It reads the
tables it needs and answers from read-only queries, and you see each one as it
runs:

- **Results as charts.** Rows with a date and numbers are drawn as lines, a
  few labels and numbers as bars, one value as a number; anything else is a
  table. Every number column is its own line or bar, and so is every value
  of a category column. Switch any chart to its table.
- **Every query in reach.** Open a step to see its SQL, colored, with **Copy**,
  **Open in a query tab** and **Save as a saved query**. SQL in answers has a
  Copy button too, and answers can hold tables.
- **Saved queries it writes.** Ask for a query to keep, such as "a weekly
  revenue report I can run again", and Ask Rida writes a saved query: a name,
  a description, and `:parameters` with types, defaults and choices. The
  database plans it before you see it. **Save** writes the file; then add it
  to a board from the same card. It can read your saved queries to reuse or
  change one, and changing one is shown as a replacement you approve.
- **Boards it lays out.** Ask what to track, or for a dashboard, and Ask
  Rida checks a few numbers, says what is worth watching, and proposes a
  board: four to six tiles, each a query that only reads, shown as a
  number against the period before, a line, bars, a list or a table. Every
  query is planned by the database first. **Create board** saves the board
  and a saved query for each tile, in a folder named after the board, and
  opens it with live numbers.
- **Changes you run.** It never writes: a change comes back as one statement,
  already checked by the database's planner, that you open in a query tab,
  review and run yourself.
- **Chats it keeps.** Each chat on a saved connection is kept once you ask
  something, and the panel opens on the latest. **Chats** lists the last 50,
  newest first, to carry one on or delete it; **New chat** starts afresh.
  They are kept in Rida's own folder, a folder per connection, without the
  rows the steps read: carrying a chat on, the model is told what was said
  and which queries ran, and runs them again to see rows.
- **Work that goes on.** Close the panel, or move to another part of Rida,
  and Ask Rida keeps working; open it again to see where it got to. When it
  finishes with the panel closed, Rida says so.

<img src="docs/screenshots/ask-saved-query.png" alt="A saved query Ask Rida wrote, with :weeks and :currency parameters, planned without errors and ready to save, above its answer with a table of orders by status" width="900">

<img src="docs/screenshots/ask-rida.png" alt="Ask Rida beside the orders table: it described two tables, ran two read-only queries, and proposed an UPDATE for review" width="900">

Its queries run in a read-only transaction with a 10 second limit and at
most 200 rows, and functions that act outside a transaction (ending
sessions, sleeping, advisory locks, reading server files) are refused. They
appear in History as run by Ask Rida.

<img src="docs/screenshots/ai-settings.png" alt="AI settings: three providers, which one Ask Rida uses, the production rule, what goes into a request, the last request sent and masked columns" width="900">

Rida hosts no models; you choose where requests go, under **Settings → AI**:

- **Providers.** Ollama on your computer, Anthropic, OpenAI, or any
  OpenAI-compatible endpoint such as a company gateway. API keys live in the
  system keychain. Requests to Anthropic go through its Messages API with
  server-side fallbacks on, so a request one model declines may be answered
  by another Anthropic model.
- **Production stays local.** Production connections use only models on this
  computer, unless you allow any provider.
- **What is sent.** Table and column names and types always; keys, indexes
  and constraints, and your recent queries, unless you turn them off. When
  Ask Rida lists your saved queries it sees their names, descriptions and
  parameters, and their SQL only while recent queries are on. Rows
  Ask Rida reads go to models on your computer, and to cloud providers only
  when you turn that on.
- **Last request sent** shows what went to the model, part by part, and the
  exact text.

<img src="docs/screenshots/add-provider.png" alt="The Add an AI provider dialog for an OpenAI-compatible gateway, with a passed test" width="440">

<img src="docs/screenshots/column-masking.png" alt="Settings, Column masking: two masked columns and how each is replaced, and customers.name suggested as a person's name" width="900">

**Settings → Column masking** lists the columns replaced on your computer
before anything is sent, wherever they appear: with a stable fake value
(the same input always gives the same fake, so values can still be
compared), with stars, or with the type only. It suggests columns whose
names look like emails, names, phone numbers, addresses, payment details or
secrets, and **Preview** shows one real value beside what a model would
see. Fakes come from a key made each time Rida starts, so they cannot be
turned back into values by guessing.

<img src="docs/screenshots/mask-column.png" alt="The Mask a column dialog: customers.email suggested as an email address, a real value beside the fake one a model sees" width="440">

### Semantic notes: teach Rida your team's words

<img src="docs/screenshots/notes.png" alt="Semantic notes: the term Paid revenue with its meaning, formula and other names, and Try it showing the SQL Ask Rida writes for revenue by month" width="900">

**Semantic notes**, opened from Schema, keep the words your team uses about
its data. A term is a metric, such as paid revenue, or a filter, such as
active customer: what it means, the SQL that computes it, other names people
say and the column that dates it. Column notes say what a name and type
leave out: units, what each status means, traps to avoid. When a question to
Ask Rida uses a term or one of its other names, Rida uses the term's SQL
instead of guessing, and shows which terms it matched; when it reads a
table, each column's note goes with it.

**Try it** shows the SQL Ask Rida would write for a question with the term
as you are editing it, checked by the database's planner without running,
and asks about anything the term leaves open, such as amounts in several
currencies. **Draft notes with Rida** writes notes and terms from the
tables' structure, never rows; drafts are marked, Ask Rida ignores them, and
nothing replaces a note you wrote until you keep it. The notes are a
plain YAML file per connection, `~/rida/notes/<connection>/notes.yaml`, to
review in git. Each term shows how many saved queries and Ask Rida questions
used it in the last 30 days; only term names and times are counted, never
the questions.

### Review a schema change before it runs

<img src="docs/screenshots/schema-change.png" alt="Review this schema change: CREATE INDEX CONCURRENTLY on orders, two queries 1.8 and 2.5 times cheaper with the index, and the safety checks: no blocking lock, under a second, 1.5 MB, DROP INDEX ready to undo it" width="900">

A schema change can come from a query tab (**Review change** shows when the
editor holds one CREATE, ALTER, DROP or REINDEX), an index a plan suggests
(**Review and build**), or a Health check whose fix is one statement. Before
anything runs, the review reads the catalog and statistics and says:

- **What Rida changed** to make it safer, such as adding `CONCURRENTLY` to an
  index on production or a large table, or naming an unnamed index so it can
  be dropped by name. **Run it as I wrote it** takes it back.
- **Safety checks:** the lock it takes and what that blocks, a rough time
  from the table's size, the disk an index needs, whether it can run in a
  transaction, and the statement that undoes it. ALTER TABLE says which
  actions read or rewrite the whole table, and suggests the safer way, such
  as `NOT VALID` then `VALIDATE CONSTRAINT`.
- **Warnings:** an index that repeats or covers another, transactions a
  concurrent build waits for, sessions using the table, a NOT NULL column
  added without a default, CASCADE.
- **Effect on queries:** the saved and recent queries that read the table,
  planned before and after. With the `hypopg` extension the index is
  hypothetical and nothing is built; off production, without it, **Try it in
  a rolled-back transaction** builds it, plans again and rolls back.

**Run on staging first** makes it on a saved connection marked staging, then
**Approve and run on production** (a second click on production) makes it
here, on a connection of its own, with a Stop button and the index build's
progress. Locks are waited for at most 5 s, so queries never queue behind
the change. A failed or stopped concurrent build is checked for the invalid
index it leaves, with **Review dropping it**. What ran is kept in History,
and **Save as migration file** writes it, with its rollback, to the
connection's `~/rida/migrations/<connection>`.

### Policies: who may write, and how much

<img src="docs/screenshots/policies.png" alt="Policies and limits: production-default used by shop-prod and analytics-replica, its rules and limits, and a test showing DELETE FROM orders blocked for having no WHERE clause" width="900">

**Policies** say what may change each connection. A connection uses the
policy that names it, or else the one for its environment: Rida starts with
`production-default`, `staging-default`, `local-default` and
`agents-read-only`. Rida's core enforces them, before anything reaches the
database; models and agents cannot read or change them.

- **Writes from you:** commit at once, a dry run first, or read-only. A dry
  run runs the write in a transaction that is rolled back and shows how
  many rows it changed; **Commit** then runs it again within the limits.
  Read-only sessions are read-only on the server too, so even a function a
  SELECT calls cannot write.
- **Writes from AI and agents:** a change Ask Rida proposed, run as
  proposed, always gets a dry run and your approval, or is refused.
- **Schema changes:** run directly, through **Review change** after you
  approve, only after the same statement ran on a staging connection, or
  never.
- **Limits on every write:** rows changed per statement (a larger change is
  rolled back, not cut short), a WHERE clause on UPDATE and DELETE, a
  statement timeout, a plan cost budget checked with EXPLAIN, statements
  that are always blocked, and an undo script kept for each commit from the
  grid, in `~/rida/undo/<connection>`.

**Test this policy** says what a policy, as you edit it, would do with a
statement, check by check, with its cost and rows planned on the open
connection without running it. Policies are one YAML file,
`~/rida/policies.yaml`, to review in git; **Import** adds policies from
another file.

### Agents and MCP: database access for coding agents

<img src="docs/screenshots/agents.png" alt="Agents and MCP: Claude Code, Cursor and a paused nightly job, today's reads, writes and blocked statements, a write waiting for review, and the settings to connect Claude Code" width="900">

Coding agents such as Claude Code, Cursor and Codex reach your databases
through Rida, over the Model Context Protocol, never with a password of
their own. **Agents** lists each agent, the connections and tools it may
use, the policy its writes follow, and what it did today. **Add agent**
gives it a token, valid for 30 days, and the settings to paste into its MCP
configuration; they run `rida mcp --agent <id>`, a small bridge to the
running app over a local socket, so Rida must be open while the agent
works. Nothing listens on the network.

- **Tools:** `list_connections`, `list_tables` and `describe`, `sample`,
  `run_readonly` and `explain`, `propose_write`, `propose_schema_change`,
  `request_status`, `list_saved_queries`, `save_query`, `create_board` and
  `add_to_board`, and your saved queries tagged `agent` that only read.
  Each can be turned off per agent.
- **Agents can keep queries and boards for you.** `save_query` saves a
  query that only reads under the connection's saved queries, tagged with
  the agent's ID; `create_board` and `add_to_board` lay saved queries out
  as numbers, charts, lists and tables. They never run anything, never
  replace a query or board you have, and an open window shows them at
  once.
- **Reads are read-only on the server,** with a 10 second limit and at most
  200 rows. Columns that look personal or secret, such as emails, phones,
  names and tokens, and those masked under Settings › AI, reach the agent
  masked.
- **Writes are proposed, not run.** Rida checks a proposed write against
  the policy, dry-runs it in a transaction that is rolled back, and asks
  you. A paused agent, or **Stop all agents**, is cut off at once.

<img src="docs/screenshots/agent-review.png" alt="Reviewing an UPDATE Claude Code proposed on shop-prod: the plan, the SQL, 512 rows with their values before and after, the safety checks and a trigger that fires for each row" width="900">

**Review** shows the agent's reason, the SQL, every row it changes with its
values before and after, the safety checks, and the triggers that will
fire. The values are read on your machine and are not sent to the agent.
**Approve** runs the write again on exactly the rows you reviewed; if they
changed since, nothing is written and the review shows the new dry run.
Each approved write is in History as the agent's, approved by you, with an
undo script in `~/rida/undo/<connection>`. A schema change opens in
**Review change**.

### Approvals: what agents asked to change

<img src="docs/screenshots/approvals.png" alt="Approvals: three requests from Claude Code waiting, one selected on shop-prod with its dry run, policy, SQL, and Claude Code's answer to why the change is needed" width="900">

**Approvals** lists what agents asked to change: waiting for you, and
approved, rejected or expired today. Each shows who asked, on which
connection, why, its dry run and policy, and its SQL. **Open full review**
shows every row before you approve. **Ask the agent why** puts a question
to the agent; it reads it the next time it checks the request, and its
answer shows beside the request. Decided requests are kept in a file per
connection, so today's list is still there after Rida restarts.

**Notify me** says how a new request is told: a banner inside Rida with a
short sound, a banner only, or only the count on Agents in the rail. While
the window is in the background, the first two also send a system
notification; clicking it opens the request.
**Approval rules** opens the policies, which say what needs approval.

### Audit log

<img src="docs/screenshots/audit.png" alt="The audit log: today's statements and agents' requests on every connection, with who ran them and what happened, and an approved write whose undo is available" width="900">

**Agents › Audit log** lists everything run on every connection, newest
first: who ran it (you, Ask Rida, an agent, or you from the command line),
on which connection, and what happened. It reads the history Rida keeps on
this computer, so nothing leaves it.

- Statements a policy **blocked** are kept too, with the policy and why,
  though they never reached the database. So are agents' requests you
  rejected or that expired, and those still waiting.
- An agent's approved write shows once, with who proposed it, the reason it
  gave, who approved it and the policy that applied.
- A write whose rows Rida kept can be **undone** from its entry: the audit
  says how many rows are unchanged since, and the undo goes through the same
  review as any other write. Larger writes point to their undo script.
- Filter by writes, blocked, agents or production, search the SQL, and
  **Export** what is shown as CSV or JSON. `rida audit` prints the same
  entries in a terminal.

### Command line

<img src="docs/screenshots/cli.png" alt="Settings, Command line: the rida commands and exit codes, the command that puts rida on the PATH, and examples of rida query, check, apply and diff" width="900">

`rida` runs from a terminal, with the same saved connections, keychain
passwords, policies and history as the app; **Settings › Command line**
lists the commands and copies the command that puts `rida` on your PATH.

```sh
rida query shop-staging --saved unpaid-orders --days 14 --format csv
rida check shop-prod                     # exit 4 when a check fails
rida diff  shop-staging -f fix_status.sql
rida apply shop-prod -f migrations/004_orders_index.sql
rida audit shop-prod --since 7d --by agents
```

- **query** only reads, in a read-only transaction, as a table, CSV or
  JSON; a saved query's parameters are given as `--name value`.
- **diff** dry-runs a write in a transaction that is rolled back and prints
  each row's values before and after.
- **apply** runs writes and schema changes under the connection's policy.
  One that needs approval is approved at the terminal, typing the
  connection's name on production; with no one at a terminal, as in CI, it
  stops with exit code 3 and waits in Rida's **Approvals** as from the
  command line. A schema change that needs review always waits there.
- **audit** prints the audit log: what ran on every connection and what
  agents asked for, by who (`--by`), with `--writes`, `--blocked`,
  `--agents` or `--production`.

Exit codes are 0 done, 1 could not run, 2 blocked by policy, 3 waiting for
approval and 4 a health check failed. A connection is a saved one's name,
or a `postgres://` URL with `--env`, its password from `PGPASSWORD`.

### Settings

<img src="docs/screenshots/settings.png" alt="Settings: density, font size, accent color, what opens on launch, rows per page, closing with pending changes and how NULL looks" width="900">

Press <kbd>⌘ ,</kbd> or **Settings** in the rail. Choose a light or dark
theme, or follow the system; compact or comfortable rows, the interface font size, an accent color, what opens on
launch (the welcome screen, saved connections, or the last connection,
connected), how many rows browsing reads at a time, and how `NULL` looks in
the grid. Closing Rida with row changes not committed asks first, unless you
turn that off. Changes apply at once and are kept in `settings.json` beside
your connections. Rida sends no usage data; there is nothing to turn off.

<img src="docs/screenshots/dark.png" alt="The table browser in the dark theme, with a row's details beside the grid" width="900">

### Fits a narrow window

<img src="docs/screenshots/narrow.png" alt="Rida in a narrow window: the tables list folded behind a menu button, and a row's details as a sheet under the grid" width="450">

Beside an editor or on a small screen, Rida keeps what matters. The tables
list folds behind ☰ and opens over the tabs, search becomes an icon that
widens when used, a row's details become a sheet under the grid, and Ask
Rida opens over the data.

### When there is nothing to show, or something goes wrong

<img src="docs/screenshots/states.png" alt="A table tab after the connection was lost: Rida counts down to its next attempt to reconnect" width="900">

Each empty or failed screen says what happened and what you can do next:

- **Lost connection.** Rida tries to reconnect on its own, waiting a little
  longer each time, and keeps the tab's pending changes. Reconnect now does
  not wait.
- **No read right.** When the database refuses to let your role read a table,
  Rida says so, and copies the `GRANT` to ask for.
- **Empty table.** Add a row, import a file or open its structure.
- **Rows on their way.** Placeholder rows show how long it has taken, with
  Cancel.
- **No search results.** The objects filter suggests the closest name when you
  made a typo.

### Also

- **Welcome screen.** Paste a `postgres://` URL or pick up a recent
  connection. A URL for a remote host opens the form first, so you choose its
  environment before connecting.
- **Environments.** Every connection is local, staging or production, shown by
  color beside its name and in its history.
- **Functions.** Read a function's source and arguments, see what it uses and
  what uses it, and try it read-only.
- **Logs.** Read the server's log and Rida's own activity.
- **A header that is the title bar** on macOS: the window buttons sit at its
  start and its empty space drags the window. Windows and Linux keep the
  system's title bar, with the navigation rail below the header on all three.
- **Resize what you look at.** Drag the line under the query editor, a
  column's edge, a row's lower edge (every row grows, and long text wraps),
  or the edge of the tables list, the row details or Ask Rida. A
  double-click puts it back, or fits a column to its values. Sizes are kept;
  a table's column widths are kept for that table.

<img src="docs/screenshots/welcome.png" alt="The welcome screen with recent connections" width="900">

## Safety by design

Rida connects to databases that matter, so these rules hold throughout the
code:

- **Passwords live only in the OS keychain.** They are never written to
  Rida's files, logs or history. So do SSH key passphrases.
- **SSH host keys are checked.** An unknown SSH server needs your say-so,
  and one whose key changed is refused.
- **Nothing logs query text, parameters, passwords or connection strings.**
- **No telemetry.** Rida makes no network calls except to your databases,
  and to the AI providers you add, only when you use Ask Rida.
- **AI reads, you write.** Ask Rida and agents run only read-only
  statements, and propose changes for you to approve. Prompts, API keys and
  agent tokens are never logged.
- **Parameters are bound,** never spliced into SQL.
- **Structure changes show their SQL and cost first,** run all-or-nothing
  where the database can, and ask once more on production.
- **Row edits are checked before they are sent,** never overwrite a row
  someone else changed, commit all-or-nothing where the database has
  transactions, and commit on production only once you type the
  connection's name. Undo follows the same rules.

Found a security problem? Please report it privately; see
[SECURITY.md](SECURITY.md).

## Getting started

Download Rida for macOS, Windows or Linux from the
[releases](https://github.com/suberahq/rida/releases).

The macOS app is not signed with an Apple Developer ID yet, so the first
time you open it, macOS says it cannot check Rida for malware and will not
open it. Open it once, then go to **System Settings → Privacy & Security**
and click **Open Anyway** next to Rida. Or, after copying Rida to
Applications, run:

```sh
xattr -dr com.apple.quarantine /Applications/Rida.app
```

### Build from source

You need Go (see `go.mod`), Node.js, Docker, GNU Make
and the Wails v3 CLI. On Linux, also install the GTK 4 and WebKitGTK 6
development packages (`libgtk-4-dev libwebkitgtk-6.0-dev` on Debian and
Ubuntu).

```sh
git clone https://github.com/suberahq/rida.git
cd rida
make tools    # install the Wails CLI pinned in go.mod
make deps     # Go modules and frontend packages
make doctor   # check the toolchain
make run      # build and start Rida
```

To try it against a local database, `make db-up` starts PostgreSQL in Docker
with a one-million-row table. Connect with:

```
postgres://rida@localhost:5432/rida
```

The password is `rida`.

`make db-mysql-up` starts MySQL 8.4 in Docker with a small shop in it
(`mysql://rida@localhost:3306/rida`, password `rida`), and `make test-mysql`
runs the MySQL driver's tests against it. `make db-mariadb-up` starts
MariaDB 11.4 with the same shop on port 3307, and `make test-mariadb`
runs the tests that differ for MariaDB. `make db-clickhouse-up` starts
ClickHouse with a million events (`clickhouse://rida@localhost:8123/rida`,
password `rida`), and `make test-clickhouse` runs its tests. `make
db-mssql-up` starts SQL Server 2022 with the same shop
(`sqlserver://rida@localhost:1433?database=rida`, password `rida`), and
`make test-mssql` runs its tests; on Apple silicon, Docker Desktop runs it
with Rosetta. `make db-mongo-up` starts MongoDB 8 with the shop
(`mongodb://rida@localhost:27017/rida`, password `rida`), and `make
test-mongo` runs its tests. `make db-redis-up` starts Redis 8 with the
shop's keys (`redis://rida@localhost:6379/0`, password `rida`), and `make
test-redis` runs its tests. `make db-weaviate-up` starts Weaviate with a small magazine
(`weaviate://localhost:8080`, API key `rida`), and `make test-weaviate` runs
its tests.

`make package` builds an installer for your OS: a `.dmg` on macOS, an
AppImage, `.deb`, `.rpm` and Arch package on Linux, or an NSIS installer on
Windows. Run `make` on its own to list every target.

## Saved queries are plain files

Each connection keeps its saved queries in a folder of its own,
`~/rida/queries/<connection>`. Each saved query is a `.sql` file there,
folders are folders, and the header lines describe the query:

```sql
-- name: Unpaid over 7 days
-- connection: shop-prod
-- description: Orders still waiting for payment after a week, oldest first.
-- tags: orders, support
-- param: days int = 7
-- param: status = pending | payment_failed
SELECT o.id, c.email, o.total, o.created_at
FROM orders o
JOIN customers c ON c.id = o.customer_id
WHERE o.status = :status
  AND o.created_at < now() - make_interval(days => :days)
ORDER BY o.created_at;
```

`-- param: name type = default` declares a parameter. `a | b` offers a list of
choices, and the first is the default. `-- connection:` repeats the name of
the connection whose folder holds the query. A query is listed only on its
connection, since its tables are not in other databases.

Everything Rida keeps for a database lives in that connection's folder:
saved queries in `~/rida/queries`, boards in `~/rida/boards`, backups in
`~/rida/backups`, migration files in `~/rida/migrations` and semantic notes
in `~/rida/notes`; its query
history and the commits kept for undo are kept apart too, beside Rida's
settings. Renaming a connection moves its folders. Saved queries and boards from older versions
move to the connection they were for when Rida starts; those tied to none
wait in `_unassigned`, and the Saved and Boards pages offer to move them to
the connection you have open. Edit the files with any editor, review
them in pull requests and share them with your team. Favorites and last runs
are kept separately, on your computer.

## Keyboard shortcuts

| Shortcut | Does |
| --- | --- |
| <kbd>⌘ K</kbd> / <kbd>Ctrl K</kbd> | Jump to a table, view, function, saved query or page |
| <kbd>⌘ P</kbd> / <kbd>Ctrl P</kbd> | Search saved queries |
| <kbd>⌘ ,</kbd> / <kbd>Ctrl ,</kbd> | Open settings |
| <kbd>⌘ Enter</kbd> / <kbd>Ctrl Enter</kbd> | Run the query, or only the selected text |
| <kbd>⌘ I</kbd> / <kbd>Ctrl I</kbd> | Ask Rida to write a query in the editor |
| <kbd>Tab</kbd> | Accept Ask Rida's suggested query |
| <kbd>Esc</kbd> | Cancel the running query, on the server |
| <kbd>↑</kbd> <kbd>↓</kbd> | Move between rows in the results |
| <kbd>←</kbd> <kbd>→</kbd> | Move between cells of the picked row |
| <kbd>Space</kbd> | Open the cell in its viewer |
| <kbd>⌘ C</kbd> / <kbd>Ctrl C</kbd> | Copy the focused cell, or the selected rows for a spreadsheet |
| <kbd>E</kbd> | Edit the picked row |
| <kbd>⌘ N</kbd> / <kbd>Ctrl N</kbd> | Add a row |
| <kbd>Shift</kbd> click, <kbd>⌘</kbd> click, <kbd>⌘ A</kbd> | Select rows for a bulk change |
| Click a column header, <kbd>Shift</kbd> click | Sort by it, add it as a further sort |
| <kbd>⌘ E</kbd> / <kbd>Ctrl E</kbd> | Edit the selected rows together |
| <kbd>⌥ ↑</kbd> <kbd>⌥ ↓</kbd> / <kbd>Alt ↑</kbd> <kbd>Alt ↓</kbd> | Move between rows in the row editor |
| <kbd>⌘ S</kbd> / <kbd>Ctrl S</kbd> | Commit pending row changes |

## How it is built

Rida is a [Wails v3](https://v3.wails.io) app: a Go core with a React and
TypeScript interface, compiled to one native binary per platform.

```
cmd/app/           the application: services the interface calls
internal/core/     sessions, running queries, row spooling, parameters
internal/driver/   the driver interface and its capabilities
internal/driver/postgres/   the PostgreSQL driver (pgx)
internal/driver/mysql/      the MySQL and MariaDB driver (go-sql-driver/mysql)
internal/driver/clickhouse/ the ClickHouse driver (its HTTP interface, no library)
internal/driver/mssql/      the SQL Server driver (microsoft/go-mssqldb)
internal/driver/mongo/      the MongoDB driver (mongo-driver), and the mongosh statements it reads
internal/driver/redis/      the Redis driver (go-redis), keys grouped into tables, and BROWSE
internal/driver/weaviate/   the Weaviate driver (its REST and GraphQL API, no library)
internal/driver/sqlite/     the SQLite driver (modernc.org/sqlite, no C compiler)
internal/sshtunnel/  SSH tunnels to databases behind a bastion host
internal/store/    connections, history, saved queries and settings on disk
internal/ai/       the model interface, and clients for Anthropic and
                   OpenAI-compatible endpoints (OpenAI, Ollama, gateways)
frontend/          the React interface
```

The core never imports a database library, and nothing outside a driver
checks which engine it is talking to. Drivers declare what they can do, and
the interface asks. That keeps new engines a matter of writing a driver.

## Roadmap

These are not built yet, and will be built when people need them. If one
matters to you, say so in an [issue](https://github.com/suberahq/rida/issues).

- **Backup and restore for SQL Server.** SQL Server's own backups are
  written on the server, so Rida would write the tables and their rows
  itself, as it does for MySQL and ClickHouse.
- **Backup and restore for Weaviate.** Objects with their vectors, without
  a storage module on the server.
- **Server log beyond PostgreSQL.** MySQL and MariaDB, SQL Server,
  ClickHouse and MongoDB, read and searched as PostgreSQL's is.
- **Objects and privileges beyond PostgreSQL.** Every object and who may do
  what, for MySQL and MariaDB, SQL Server and ClickHouse.
- **Edit structure in MongoDB and Weaviate.** MongoDB's indexes and
  validation rules, and Weaviate's classes and properties, previewed before
  they change.
- **More databases.** Each engine is its own package behind one interface,
  so adding one does not touch the rest.

## Contributing

Contributions are welcome. Rida uses the
[Developer Certificate of Origin](https://developercertificate.org/), so sign
off your commits with `git commit -s`. Read [CONTRIBUTING.md](CONTRIBUTING.md)
for the development setup, tests and the rules the code follows, and open an
issue to discuss a large change first.

## License

Rida is open source under the [Apache License 2.0](LICENSE).

Copyright 2026 [Subera OÜ](https://suberahq.com).
