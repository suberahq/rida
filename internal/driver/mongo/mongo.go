// Package mongo is the MongoDB driver, through the official Go driver.
//
// MongoDB has no SQL. A connection is to one database; its collections
// and views are tables in one schema named for it, with their documents'
// top-level fields as columns, _id first. Statements are written as in
// mongosh, db.orders.find({status: "paid"}).sort({at: -1}).limit(10),
// read by a parser of the literals queries are written in (see shell.go),
// not run as JavaScript.
//
// Bound values are $1, $2…: the connection gives each the type its field
// holds in the collection, so the grid's filters compare a number with a
// number and an _id with an ObjectId.
package mongo

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/suberahq/rida/internal/driver"
)

func init() { driver.Register(mgDriver{}) }

// Name is the driver's name.
const Name = "mongodb"

type mgDriver struct{}

func (mgDriver) Name() string { return Name }

func (mgDriver) Info() driver.Info {
	return driver.Info{
		Label:         "MongoDB",
		DumpStructure: true,
		BackupExt:     ".js",
		BackupNote: "Rida writes the mongosh statements itself, over a connection of its own: each collection with its " +
			"options, documents and indexes, and the views. Values keep their BSON types. Each collection is read as it is " +
			"when Rida reaches it; there is no one snapshot of the whole database.",
		Order:         50,
		DefaultPort:   27017,
		URLSchemes:    []string{"mongodb", "mongodb+srv"},
		StructureNote: "MongoDB collections have no fixed columns: these are the fields Rida found in a sample of documents.",
		QueryLanguage: "mongosh",
		QueryNote: "MongoDB has no SQL: write one statement as in mongosh, such as " +
			"db.orders.find({status: \"paid\", total: {$gt: 100}}, {number: 1, total: 1}).sort({at: -1}).limit(20) or " +
			"db.orders.aggregate([{$group: {_id: \"$status\", n: {$sum: 1}}}, {$sort: {n: -1}}]). " +
			"Wherever these instructions say SQL, SELECT or LIMIT, use find, aggregate and limit; collections are the tables and fields the columns. " +
			"Only literal values work, with ObjectId(\"…\"), ISODate(\"…\") and NumberDecimal(\"…\"); no JavaScript variables or functions. " +
			"Reads are find, findOne, aggregate (without $out or $merge), countDocuments and distinct.",
	}
}

func (mgDriver) Capabilities() driver.Capabilities {
	return driver.Capabilities{Activity: true, Health: true, Explain: true, EditRows: true, Import: true, Backup: true, Dump: true}
}

func (mgDriver) Dialect() driver.Dialect { return dialect{} }

// selectTimeout bounds finding the server: a wrong host fails in seconds,
// not the driver's half a minute.
var selectTimeout = 10 * time.Second

func (mgDriver) Open(ctx context.Context, cfg driver.ConnConfig) (driver.Conn, error) {
	srv := srvHost(ctx, cfg)
	secure := cfg.TLS != driver.TLSOff || srv
	if secure && !srv && cfg.TLS == driver.TLSPrefer {
		// The driver would retry TLS until it gives up; asking once is
		// quicker.
		secure = offersTLS(ctx, cfg)
	}
	c, err := open(ctx, cfg, srv, secure, "")
	// Most logins are made in admin: try there when the database's own
	// does not know the login and nothing names where it is.
	if err != nil && authFailed(err) && cfg.User != "" && cfg.Options["authSource"] == "" && cfg.Database != "" && cfg.Database != "admin" && !srv {
		if c2, err2 := open(ctx, cfg, srv, secure, "admin"); err2 == nil {
			return c2, nil
		}
	}
	return c, err
}

// srvHost reports whether the host is a name with a DNS SRV record for
// MongoDB, as an Atlas cluster's is, which is then connected to as
// mongodb+srv: the record names the servers.
func srvHost(ctx context.Context, cfg driver.ConnConfig) bool {
	if cfg.Options["srv"] == "true" {
		return true
	}
	if cfg.Tunnel != nil || net.ParseIP(cfg.Host) != nil || !strings.Contains(cfg.Host, ".") || cfg.Host == "localhost" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, addrs, err := net.DefaultResolver.LookupSRV(ctx, "mongodb", "tcp", cfg.Host)
	return err == nil && len(addrs) > 0
}

// offersTLS reports whether the server answers a TLS handshake. When it
// cannot tell, as when the server is not reached, it says yes, and the
// connection fails with the real reason.
func offersTLS(ctx context.Context, cfg driver.ConnConfig) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	port := cfg.Port
	if port == 0 {
		port = 27017
	}
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(port))
	var conn net.Conn
	var err error
	if cfg.Tunnel != nil {
		conn, err = cfg.Tunnel.Dial(ctx, "tcp", addr)
	} else {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return true
	}
	defer conn.Close()
	_, err = mgDriver{}.StartTLS(ctx, conn, driver.ConnConfig{Host: cfg.Host, TLS: driver.TLSRequire})
	return !errors.Is(err, driver.ErrTLSNotOffered)
}

func open(ctx context.Context, cfg driver.ConnConfig, srv, secure bool, authSource string) (*mgConn, error) {
	// The name tells this connection's own operations from the server's
	// others, in Activity.
	app := "Rida " + newAppID()
	opts := options.Client().SetAppName(app).SetServerSelectionTimeout(selectTimeout).SetConnectTimeout(10 * time.Second).SetMaxPoolSize(2)
	host := cfg.Host
	if srv {
		opts.ApplyURI("mongodb+srv://" + host + "/")
	} else {
		port := cfg.Port
		if port == 0 {
			port = 27017
		}
		opts.SetHosts([]string{net.JoinHostPort(host, strconv.Itoa(port))}).SetDirect(true)
	}
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if cfg.Tunnel != nil {
		opts.SetDialer(tunnelDialer{cfg.Tunnel})
	}
	if secure {
		tc, err := cfg.TLSConfig()
		if err != nil {
			return nil, err
		}
		if cfg.TLS == driver.TLSPrefer && !srv {
			tc.InsecureSkipVerify = true
		}
		opts.SetTLSConfig(tc)
	}
	if cfg.User != "" {
		cred := options.Credential{Username: cfg.User, Password: cfg.Password, PasswordSet: true}
		cred.AuthSource = authSource
		if cred.AuthSource == "" {
			cred.AuthSource = cfg.Options["authSource"]
		}
		if cred.AuthSource == "" && !srv {
			cred.AuthSource = cfg.Database
		}
		if m := cfg.Options["authMechanism"]; m != "" {
			cred.AuthMechanism = m
		}
		opts.SetAuth(cred)
	}
	if rs := cfg.Options["replicaSet"]; rs != "" && !srv {
		opts.SetReplicaSet(rs).SetDirect(false)
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, err
	}
	c := &mgConn{app: app, client: client, dbName: cfg.Database, samples: map[string]sample{}, sessionNumbers: map[string]int32{}}
	if c.dbName == "" {
		c.dbName = "test"
	}
	c.db = client.Database(c.dbName)
	if err := c.hello(ctx); err != nil {
		client.Disconnect(context.Background())
		return nil, err
	}
	return c, nil
}

type tunnelDialer struct{ t driver.Tunnel }

func (d tunnelDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.t.Dial(ctx, network, addr)
}

type mgConn struct {
	app     string // the name the connection gives the server
	client  *mongo.Client
	db      *mongo.Database
	dbName  string
	version string

	mu       sync.Mutex
	closed   bool
	readOnly bool
	samples  map[string]sample
	// sessionNumbers number idle sessions holding a transaction, which
	// have no connection to go by, for Activity.
	sessionNumbers map[string]int32
	lastNumber     int32
}

// hello reads the server's version, and checks the login by listing the
// database's collections, which buildInfo does not need.
func (c *mgConn) hello(ctx context.Context) error {
	var info struct {
		Version string `bson:"version"`
	}
	if err := c.db.RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&info); err != nil {
		return err
	}
	c.version = info.Version
	_, err := c.db.ListCollectionNames(ctx, bson.D{}, options.ListCollections().SetNameOnly(true).SetAuthorizedCollections(true))
	return err
}

func (c *mgConn) ServerVersion() string { return c.version }
func (c *mgConn) ProcessID() uint32     { return 0 }

func (c *mgConn) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *mgConn) Close(ctx context.Context) error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return c.client.Disconnect(ctx)
}

// SetReadOnly: MongoDB has no read-only session, so the connection keeps
// one, refusing statements that write.
func (c *mgConn) SetReadOnly(_ context.Context, on bool) error {
	c.mu.Lock()
	c.readOnly = on
	c.mu.Unlock()
	return nil
}

// ErrWrites is returned for a statement that writes on a read-only
// connection.
var ErrWrites = errors.New("this connection is read-only, and the statement may change data")

// Query runs one shell statement.
func (c *mgConn) Query(ctx context.Context, text string, args ...any) (driver.RowStream, error) {
	c.mu.Lock()
	ro := c.readOnly
	c.mu.Unlock()
	return c.query(ctx, text, args, ro)
}

func (c *mgConn) query(ctx context.Context, text string, args []any, readOnly bool) (driver.RowStream, error) {
	st, err := parse(text)
	if err != nil {
		return nil, err
	}
	if readOnly && writes(st) {
		return nil, ErrWrites
	}
	if st, err = c.bind(ctx, st, args); err != nil {
		return nil, err
	}
	return c.run(ctx, st)
}

// writes reports whether a statement may change anything.
func writes(st statement) bool {
	if st.coll == "" {
		switch st.method {
		case "getCollectionNames", "getCollectionInfos", "stats", "getName", "version":
			return false
		case "runCommand":
			d, _ := first(st.args).(bson.D)
			return len(d) == 0 || !readCommands[d[0].Key]
		}
		return true
	}
	switch st.method {
	case "find", "findOne", "countDocuments", "estimatedDocumentCount", "count", "distinct", "getIndexes", "explain":
		return false
	case "aggregate":
		pipeline, _ := first(st.args).(bson.A)
		for _, s := range pipeline {
			if d, ok := s.(bson.D); ok && len(d) > 0 && (d[0].Key == "$out" || d[0].Key == "$merge") {
				return true
			}
		}
		return false
	}
	return true
}

// readCommands are the database commands that only read.
var readCommands = map[string]bool{
	"find": true, "aggregate": true, "count": true, "distinct": true, "listCollections": true, "listIndexes": true,
	"dbStats": true, "collStats": true, "buildInfo": true, "serverStatus": true, "ping": true, "hello": true,
	"isMaster": true, "connectionStatus": true, "hostInfo": true, "listDatabases": true, "explain": true,
	"currentOp": true, "getParameter": true, "dataSize": true, "validate": false,
}

// run carries out a bound statement.
func (c *mgConn) run(ctx context.Context, st statement) (driver.RowStream, error) {
	if st.coll == "" {
		return c.runDB(ctx, st)
	}
	coll := c.db.Collection(st.coll)
	arg := func(i int) any {
		if i < len(st.args) && st.args[i] != nil {
			return st.args[i]
		}
		return bson.D{}
	}
	switch st.method {
	case "find", "findOne":
		fo := options.Find()
		if len(st.args) > 1 && st.args[1] != nil {
			fo.SetProjection(st.args[1])
		}
		count := false
		for _, ch := range st.chain {
			switch ch.name {
			case "sort":
				fo.SetSort(first(ch.args))
			case "limit":
				n, _ := toInt64(first(ch.args))
				fo.SetLimit(n)
			case "skip":
				n, _ := toInt64(first(ch.args))
				fo.SetSkip(n)
			case "projection", "project":
				fo.SetProjection(first(ch.args))
			case "hint":
				fo.SetHint(first(ch.args))
			case "count", "itcount", "size":
				count = true
			case "toArray", "pretty", "batchSize":
			default:
				return nil, fmt.Errorf("Rida does not run .%s() on find", ch.name)
			}
		}
		if count {
			n, err := coll.CountDocuments(ctx, arg(0))
			if err != nil {
				return nil, err
			}
			return single("count", strconv.FormatInt(n, 10), "long", "COUNT"), nil
		}
		if st.method == "findOne" {
			fo.SetLimit(1)
		}
		cur, err := coll.Find(ctx, arg(0), fo)
		if err != nil {
			return nil, err
		}
		return newStream(ctx, cur, c.columnHint(st.coll), strings.ToUpper(st.method))
	case "aggregate":
		for _, ch := range st.chain {
			if ch.name != "toArray" && ch.name != "pretty" {
				return nil, fmt.Errorf("Rida does not run .%s() on aggregate", ch.name)
			}
		}
		pipeline, ok := arg(0).(bson.A)
		if !ok {
			return nil, errors.New("aggregate takes a pipeline: a list of stages, such as [{$match: {…}}, {$group: {…}}]")
		}
		cur, err := coll.Aggregate(ctx, pipeline)
		if err != nil {
			return nil, err
		}
		return newStream(ctx, cur, nil, "AGGREGATE")
	case "countDocuments", "count":
		n, err := coll.CountDocuments(ctx, arg(0))
		if err != nil {
			return nil, err
		}
		return single("count", strconv.FormatInt(n, 10), "long", "COUNT"), nil
	case "estimatedDocumentCount":
		n, err := coll.EstimatedDocumentCount(ctx)
		if err != nil {
			return nil, err
		}
		return single("count", strconv.FormatInt(n, 10), "long", "COUNT"), nil
	case "distinct":
		field, ok := first(st.args).(string)
		if !ok {
			return nil, errors.New("distinct takes a field's name")
		}
		res := coll.Distinct(ctx, field, arg(1))
		if err := res.Err(); err != nil {
			return nil, err
		}
		raw, err := res.Raw()
		if err != nil {
			return nil, err
		}
		vals, _ := raw.Values()
		rows := make([][][]byte, len(vals))
		kind := ""
		for i, v := range vals {
			rows[i] = [][]byte{text(v)}
			kind = mergeType(kind, typeName(v.Type))
		}
		return &fixedStream{cols: []driver.Column{{Name: field, Type: kind}}, rows: rows, i: -1, res: driver.Result{Tag: "DISTINCT", RowsAffected: -1}}, nil
	case "getIndexes":
		cur, err := coll.Indexes().List(ctx)
		if err != nil {
			return nil, err
		}
		return newStream(ctx, cur, nil, "INDEXES")
	case "insertOne":
		if _, err := coll.InsertOne(ctx, arg(0)); err != nil {
			return nil, err
		}
		return done("INSERT", 1), nil
	case "insertMany":
		docs, ok := arg(0).(bson.A)
		if !ok {
			return nil, errors.New("insertMany takes a list of documents")
		}
		res, err := coll.InsertMany(ctx, []any(docs))
		if err != nil {
			return nil, err
		}
		return done("INSERT", int64(len(res.InsertedIDs))), nil
	case "updateOne", "updateMany", "replaceOne":
		var res *mongo.UpdateResult
		var err error
		up := upsert(st)
		switch st.method {
		case "updateOne":
			res, err = coll.UpdateOne(ctx, arg(0), arg(1), options.UpdateOne().SetUpsert(up))
		case "updateMany":
			res, err = coll.UpdateMany(ctx, arg(0), arg(1), options.UpdateMany().SetUpsert(up))
		default:
			res, err = coll.ReplaceOne(ctx, arg(0), arg(1), options.Replace().SetUpsert(up))
		}
		if err != nil {
			return nil, err
		}
		return done("UPDATE", res.ModifiedCount+res.UpsertedCount), nil
	case "deleteOne", "deleteMany":
		var res *mongo.DeleteResult
		var err error
		if st.method == "deleteOne" {
			res, err = coll.DeleteOne(ctx, arg(0))
		} else {
			res, err = coll.DeleteMany(ctx, arg(0))
		}
		if err != nil {
			return nil, err
		}
		return done("DELETE", res.DeletedCount), nil
	case "drop":
		if err := coll.Drop(ctx); err != nil {
			return nil, err
		}
		return done("DROP", -1), nil
	case "createIndex":
		io := options.Index()
		if o, ok := arg(1).(bson.D); ok {
			for _, e := range o {
				switch e.Key {
				case "name":
					s, _ := e.Value.(string)
					io.SetName(s)
				case "unique":
					b, _ := e.Value.(bool)
					io.SetUnique(b)
				case "sparse":
					b, _ := e.Value.(bool)
					io.SetSparse(b)
				case "partialFilterExpression":
					io.SetPartialFilterExpression(e.Value)
				case "expireAfterSeconds":
					n, _ := toInt64(e.Value)
					io.SetExpireAfterSeconds(int32(n))
				default:
					return nil, fmt.Errorf("Rida does not set %s on an index", e.Key)
				}
			}
		}
		if _, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: arg(0), Options: io}); err != nil {
			return nil, err
		}
		return done("CREATE INDEX", -1), nil
	case "dropIndex":
		name, ok := first(st.args).(string)
		if !ok {
			return nil, errors.New("dropIndex takes the index's name")
		}
		if err := coll.Indexes().DropOne(ctx, name); err != nil {
			return nil, err
		}
		return done("DROP INDEX", -1), nil
	}
	return nil, fmt.Errorf("Rida does not run %s on a collection", st.method)
}

// upsert reads an update's third argument: {upsert: true}.
func upsert(st statement) bool {
	if len(st.args) > 2 {
		if o, ok := st.args[2].(bson.D); ok {
			for _, e := range o {
				if e.Key == "upsert" {
					v, _ := e.Value.(bool)
					return v
				}
			}
		}
	}
	return false
}

func (c *mgConn) runDB(ctx context.Context, st statement) (driver.RowStream, error) {
	switch st.method {
	case "getCollectionNames":
		names, err := c.db.ListCollectionNames(ctx, bson.D{})
		if err != nil {
			return nil, err
		}
		rows := make([][][]byte, len(names))
		for i, n := range names {
			rows[i] = [][]byte{[]byte(n)}
		}
		return &fixedStream{cols: []driver.Column{{Name: "name", Type: "string"}}, rows: rows, i: -1, res: driver.Result{Tag: "COLLECTIONS", RowsAffected: -1}}, nil
	case "getName":
		return single("name", c.dbName, "string", "NAME"), nil
	case "version":
		return single("version", c.version, "string", "VERSION"), nil
	case "stats", "runCommand":
		cmd := bson.D{{Key: "dbStats", Value: 1}}
		if st.method == "runCommand" {
			d, ok := first(st.args).(bson.D)
			if !ok || len(d) == 0 {
				return nil, errors.New("runCommand takes a command, such as {dbStats: 1}")
			}
			cmd = d
		}
		raw, err := c.db.RunCommand(ctx, cmd).Raw()
		if err != nil {
			return nil, err
		}
		return docStream([]bson.Raw{raw}, "COMMAND"), nil
	case "createCollection":
		name, ok := first(st.args).(string)
		if !ok {
			return nil, errors.New("createCollection takes the collection's name")
		}
		cmd := bson.D{{Key: "create", Value: name}}
		if o, ok := st.args[min(1, len(st.args)-1)].(bson.D); ok && len(st.args) > 1 {
			cmd = append(cmd, o...)
		}
		if err := c.db.RunCommand(ctx, cmd).Err(); err != nil {
			return nil, err
		}
		return done("CREATE COLLECTION", -1), nil
	}
	return nil, fmt.Errorf("Rida does not run db.%s()", st.method)
}

func done(tag string, n int64) driver.RowStream {
	return &fixedStream{i: -1, res: driver.Result{Tag: tag, RowsAffected: n}}
}

func single(name, value, typ, tag string) driver.RowStream {
	return &fixedStream{cols: []driver.Column{{Name: name, Type: typ}}, rows: [][][]byte{{[]byte(value)}}, i: -1, res: driver.Result{Tag: tag, RowsAffected: -1}}
}

// fixedStream serves rows already read.
type fixedStream struct {
	cols []driver.Column
	rows [][][]byte
	i    int
	res  driver.Result
}

func (s *fixedStream) Columns() []driver.Column { return s.cols }
func (s *fixedStream) Next() bool {
	s.i++
	return s.i < len(s.rows)
}
func (s *fixedStream) Row() [][]byte         { return s.rows[s.i] }
func (s *fixedStream) Err() error            { return nil }
func (s *fixedStream) Result() driver.Result { return s.res }
func (s *fixedStream) Close() error          { return nil }

// docStream serves documents read whole, as rows.
func docStream(docs []bson.Raw, tag string) driver.RowStream {
	cols := columnsOf(nil, docs)
	s := &fixedStream{cols: cols, i: -1, res: driver.Result{Tag: tag, RowsAffected: -1}}
	for _, d := range docs {
		s.rows = append(s.rows, row(cols, d))
	}
	return s
}

// headDocs are how many documents are read before the columns are
// settled: their fields, in the order they first appear.
const headDocs = 500

// cursorStream reads a cursor. Columns come from the first documents; a
// field that first appears later is left out.
type cursorStream struct {
	ctx  context.Context
	cur  *mongo.Cursor
	cols []driver.Column
	head []bson.Raw
	row  [][]byte
	err  error
	tag  string
	n    int64
}

func newStream(ctx context.Context, cur *mongo.Cursor, hint []driver.Column, tag string) (*cursorStream, error) {
	s := &cursorStream{ctx: ctx, cur: cur, tag: tag}
	for len(s.head) < headDocs && cur.Next(ctx) {
		s.head = append(s.head, append(bson.Raw(nil), cur.Current...))
	}
	if err := cur.Err(); err != nil {
		cur.Close(context.Background())
		return nil, err
	}
	s.cols = columnsOf(hint, s.head)
	return s, nil
}

func (s *cursorStream) Columns() []driver.Column { return s.cols }

func (s *cursorStream) Next() bool {
	var doc bson.Raw
	if len(s.head) > 0 {
		doc, s.head = s.head[0], s.head[1:]
	} else if s.cur.Next(s.ctx) {
		doc = s.cur.Current
	} else {
		s.err = s.cur.Err()
		return false
	}
	s.row = row(s.cols, doc)
	s.n++
	return true
}

func (s *cursorStream) Row() [][]byte { return s.row }
func (s *cursorStream) Err() error {
	if s.err != nil && s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	return s.err
}
func (s *cursorStream) Result() driver.Result {
	return driver.Result{Tag: s.tag + " " + strconv.FormatInt(s.n, 10), RowsAffected: -1}
}
func (s *cursorStream) Close() error { return s.cur.Close(context.Background()) }

// columnsOf lists the documents' top-level fields in the order they first
// appear, after those of hint that any document has, with the type each
// holds. _id comes first.
func columnsOf(hint []driver.Column, docs []bson.Raw) []driver.Column {
	index := map[string]int{}
	var cols []driver.Column
	add := func(name, typ string) {
		if i, ok := index[name]; ok {
			cols[i].Type = mergeType(cols[i].Type, typ)
			return
		}
		index[name] = len(cols)
		cols = append(cols, driver.Column{Name: name, Type: typ})
	}
	seen := map[string]string{}
	for _, d := range docs {
		elems, _ := d.Elements()
		for _, e := range elems {
			seen[e.Key()] = mergeType(seen[e.Key()], typeName(e.Value().Type))
		}
	}
	if _, ok := seen["_id"]; ok {
		add("_id", seen["_id"])
	}
	for _, h := range hint {
		if t, ok := seen[h.Name]; ok {
			add(h.Name, t)
		}
	}
	for _, d := range docs {
		elems, _ := d.Elements()
		for _, e := range elems {
			add(e.Key(), typeName(e.Value().Type))
		}
	}
	return cols
}

// row is a document's values for cols; a field it lacks is NULL.
func row(cols []driver.Column, d bson.Raw) [][]byte {
	out := make([][]byte, len(cols))
	for i, c := range cols {
		if v, err := d.LookupErr(c.Name); err == nil {
			out[i] = text(v)
		}
	}
	return out
}

// mergeType is the type of a column holding a and b: "mixed" when they
// differ, ignoring nulls.
func mergeType(a, b string) string {
	switch {
	case a == "" || a == "null":
		return b
	case b == "" || b == "null" || a == b:
		return a
	}
	return "mixed"
}

func typeName(t bson.Type) string {
	switch t {
	case bson.TypeString:
		return "string"
	case bson.TypeInt32:
		return "int"
	case bson.TypeInt64:
		return "long"
	case bson.TypeDouble:
		return "double"
	case bson.TypeDecimal128:
		return "decimal"
	case bson.TypeBoolean:
		return "bool"
	case bson.TypeObjectID:
		return "objectId"
	case bson.TypeDateTime:
		return "date"
	case bson.TypeEmbeddedDocument:
		return "object"
	case bson.TypeArray:
		return "array"
	case bson.TypeBinary:
		return "binData"
	case bson.TypeNull, bson.TypeUndefined:
		return "null"
	case bson.TypeRegex:
		return "regex"
	case bson.TypeTimestamp:
		return "timestamp"
	}
	return t.String()
}

// text writes a value as Rida shows it; nil is null. Documents and
// arrays are relaxed Extended JSON.
func text(v bson.RawValue) []byte {
	switch v.Type {
	case bson.TypeNull, bson.TypeUndefined:
		return nil
	case bson.TypeString:
		return []byte(v.StringValue())
	case bson.TypeInt32:
		return strconv.AppendInt(nil, int64(v.Int32()), 10)
	case bson.TypeInt64:
		return strconv.AppendInt(nil, v.Int64(), 10)
	case bson.TypeDouble:
		return strconv.AppendFloat(nil, v.Double(), 'g', -1, 64)
	case bson.TypeDecimal128:
		return []byte(v.Decimal128().String())
	case bson.TypeBoolean:
		return strconv.AppendBool(nil, v.Boolean())
	case bson.TypeObjectID:
		return []byte(v.ObjectID().Hex())
	case bson.TypeDateTime:
		return []byte(time.UnixMilli(v.DateTime()).UTC().Format("2006-01-02T15:04:05.000Z"))
	case bson.TypeBinary:
		sub, data := v.Binary()
		if sub == 4 && len(data) == 16 {
			h := hex.EncodeToString(data)
			return []byte(h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:])
		}
		return []byte(`\x` + hex.EncodeToString(data))
	case bson.TypeRegex:
		p, o := v.Regex()
		return []byte("/" + p + "/" + o)
	case bson.TypeTimestamp:
		t, i := v.Timestamp()
		return []byte(fmt.Sprintf("Timestamp(%d, %d)", t, i))
	case bson.TypeMinKey:
		return []byte("MinKey")
	case bson.TypeMaxKey:
		return []byte("MaxKey")
	}
	b, err := bson.MarshalExtJSON(bson.D{{Key: "v", Value: v}}, false, false)
	if err != nil {
		return []byte(v.String())
	}
	s := strings.TrimSuffix(strings.TrimPrefix(string(b), `{"v":`), "}")
	return []byte(s)
}

// ServerLog: MongoDB keeps its log in memory, read with getLog; not yet.
func (c *mgConn) ServerLog(context.Context, driver.LogCursor, int64) (driver.LogChunk, error) {
	return driver.LogChunk{}, errors.ErrUnsupported
}

var (
	_ driver.Conn           = (*mgConn)(nil)
	_ driver.ReadOnlyConn   = (*mgConn)(nil)
	_ driver.LookupConn     = (*mgConn)(nil)
	_ driver.ReadOnlySetter = (*mgConn)(nil)
)
