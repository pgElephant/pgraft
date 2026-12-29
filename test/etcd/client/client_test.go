// Package client tests a running pgraft cluster with the official Go client of
// etcd, over gRPC.
//
//	go test -c -o client.test
//	./client.test -test.v -endpoints http://127.0.0.1:2379,http://127.0.0.1:2381
//
// test/t/044_etcd_go_client.pl starts a cluster and runs it.  With -control,
// which that test gives, the program asks for a change of leader by writing a
// line such as "@crash" to its output, and goes on when it reads a line.
// Without it the tests that need one are skipped.
//
// The store may hold other keys: each test uses a prefix of its own.
package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/client/v3/concurrency"
)

var (
	endpoints = flag.String("endpoints", "http://127.0.0.1:2379", "client URLs of the members, separated by commas")
	user      = flag.String("user", "", "user name")
	password  = flag.String("password", "", "password")
	caFile    = flag.String("cacert", "", "file with the authority of the servers' certificates, for https")
	control   = flag.Bool("control", false, "changes of leader can be asked for")
	manage    = flag.Bool("auth", false, "users and roles may be enabled for a moment")

	run = time.Now().UnixNano() // sets the keys apart from those of other runs
)

const callTimeout = 15 * time.Second

func config(t *testing.T) clientv3.Config {
	cfg := clientv3.Config{Endpoints: strings.Split(*endpoints, ","), Username: *user, Password: *password,
		DialTimeout: callTimeout}
	if *caFile != "" {
		pem, err := os.ReadFile(*caFile)
		if err != nil {
			t.Fatal(err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			t.Fatalf("%s has no certificate", *caFile)
		}
		cfg.TLS = &tls.Config{RootCAs: pool}
	}
	return cfg
}

func connect(t *testing.T) *clientv3.Client {
	t.Helper()
	return connectAs(t, *user, *password)
}

func connectAs(t *testing.T, name, password string) *clientv3.Client {
	t.Helper()
	cfg := config(t)
	cfg.Username, cfg.Password = name, password
	c, err := clientv3.New(cfg)
	if err != nil {
		t.Fatalf("cannot connect: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func timeout(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func soon(t *testing.T) context.Context { return timeout(t, callTimeout) }

func prefix(t *testing.T) string { return fmt.Sprintf("%s-%d/", t.Name(), run) }

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func put(t *testing.T, c *clientv3.Client, key, value string, opts ...clientv3.OpOption) *clientv3.PutResponse {
	t.Helper()
	return must[*clientv3.PutResponse](t)(c.Put(soon(t), key, value, opts...))
}

func get(t *testing.T, c *clientv3.Client, key string, opts ...clientv3.OpOption) *clientv3.GetResponse {
	t.Helper()
	return must[*clientv3.GetResponse](t)(c.Get(soon(t), key, opts...))
}

func pairs(kvs []*mvccpb.KeyValue, prefix string) string {
	var out []string
	for _, kv := range kvs {
		out = append(out, strings.TrimPrefix(string(kv.Key), prefix)+"="+string(kv.Value))
	}
	return strings.Join(out, " ")
}

func wantPairs(t *testing.T, what string, r *clientv3.GetResponse, prefix, want string) {
	t.Helper()
	if got := pairs(r.Kvs, prefix); got != want {
		t.Errorf("%s: got %q, want %q", what, got, want)
	}
}

func wantError(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s: %v, want %v", what, err, want)
	}
}

func TestReads(t *testing.T) {
	c, p := connect(t), prefix(t)
	first := put(t, c, p+"a", "3").Header.Revision
	put(t, c, p+"b", "2")
	put(t, c, p+"c", "1")
	put(t, c, p+"a", "4")

	all := clientv3.WithPrefix()
	r := get(t, c, p, all)
	wantPairs(t, "prefix", r, p, "a=4 b=2 c=1")
	if r.Count != 3 || r.More || r.Kvs[0].Version != 2 || r.Kvs[0].CreateRevision != first || r.Header.ClusterId == 0 {
		t.Errorf("prefix: %+v", r)
	}
	r = get(t, c, p, all, clientv3.WithLimit(2))
	wantPairs(t, "limit", r, p, "a=4 b=2")
	if !r.More || r.Count != 3 {
		t.Errorf("limit: %+v", r)
	}
	wantPairs(t, "range", get(t, c, p+"a", clientv3.WithRange(p+"c")), p, "a=4 b=2")
	wantPairs(t, "keys only", get(t, c, p, all, clientv3.WithKeysOnly()), p, "a= b= c=")
	wantPairs(t, "by value", get(t, c, p, all, clientv3.WithSort(clientv3.SortByValue, clientv3.SortAscend)), p, "c=1 b=2 a=4")
	wantPairs(t, "last changed", get(t, c, p, clientv3.WithLastRev()...), p, "a=4")
	wantPairs(t, "in the past", get(t, c, p, all, clientv3.WithRev(first)), p, "a=3")
	wantPairs(t, "serializable", get(t, c, p+"none", clientv3.WithSerializable()), p, "")
	if r = get(t, c, p, all, clientv3.WithCountOnly()); r.Count != 3 || len(r.Kvs) != 0 {
		t.Errorf("count: %+v", r)
	}
}

func TestWrites(t *testing.T) {
	c, p := connect(t), prefix(t)
	put(t, c, p+"a", "1")
	if r := put(t, c, p+"a", "2", clientv3.WithPrevKV()); r.PrevKv == nil || string(r.PrevKv.Value) != "1" {
		t.Errorf("the previous value: %+v", r)
	}
	bytes := "\x00\xff\xfe"
	put(t, c, p+bytes, bytes)
	wantPairs(t, "bytes", get(t, c, p+bytes), p, bytes+"="+bytes)

	large := strings.Repeat("x", 1<<20)
	put(t, c, p+"large", large)
	if r := get(t, c, p+"large"); len(r.Kvs) != 1 || string(r.Kvs[0].Value) != large {
		t.Error("a value of 1 MB came back changed")
	}

	r := must[*clientv3.DeleteResponse](t)(c.Delete(soon(t), p, clientv3.WithPrefix(), clientv3.WithPrevKV()))
	if r.Deleted != 3 || len(r.PrevKvs) != 3 {
		t.Errorf("delete: %d deleted, %d returned", r.Deleted, len(r.PrevKvs))
	}

	// Many at a time over one connection.
	const writers, each = 20, 10
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < each; n++ {
				if _, err := c.Put(soon(t), fmt.Sprintf("%s%d/%d", p, w, n), "x"); err != nil {
					t.Errorf("concurrent put: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if n := get(t, c, p, clientv3.WithPrefix(), clientv3.WithCountOnly()).Count; n != writers*each {
		t.Errorf("%d keys after concurrent puts, want %d", n, writers*each)
	}
}

func TestTransactions(t *testing.T) {
	c, p := connect(t), prefix(t)
	put(t, c, p+"a", "1")
	r := must[*clientv3.TxnResponse](t)(c.Txn(soon(t)).
		If(clientv3.Compare(clientv3.Value(p+"a"), "=", "1"), clientv3.Compare(clientv3.CreateRevision(p+"b"), "=", 0)).
		Then(clientv3.OpPut(p+"b", "2"), clientv3.OpGet(p, clientv3.WithPrefix()),
			clientv3.OpTxn([]clientv3.Cmp{clientv3.Compare(clientv3.Version(p+"b"), ">", 5)}, nil,
				[]clientv3.Op{clientv3.OpDelete(p + "a")})).
		Else(clientv3.OpGet(p + "a")).Commit())
	if !r.Succeeded || len(r.Responses) != 3 {
		t.Fatalf("transaction: %+v", r)
	}
	if got := pairs(r.Responses[1].GetResponseRange().Kvs, p); got != "a=1 b=2" {
		t.Errorf("a read in the transaction: %q", got)
	}
	if nested := r.Responses[2].GetResponseTxn(); nested.Succeeded || nested.Responses[0].GetResponseDeleteRange().Deleted != 1 {
		t.Errorf("nested transaction: %+v", nested)
	}
	wantPairs(t, "afterwards", get(t, c, p, clientv3.WithPrefix()), p, "b=2")

	r = must[*clientv3.TxnResponse](t)(c.Txn(soon(t)).
		If(clientv3.Compare(clientv3.ModRevision(p+"b"), "<", 1)).
		Then(clientv3.OpDelete(p + "b")).Else(clientv3.OpGet(p + "b")).Commit())
	if r.Succeeded || pairs(r.Responses[0].GetResponseRange().Kvs, p) != "b=2" {
		t.Errorf("the other branch: %+v", r)
	}

	// Retried by the client until nothing has changed in between.
	put(t, c, p+"n", "")
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := concurrency.NewSTM(c, func(s concurrency.STM) error {
				s.Put(p+"n", s.Get(p+"n")+"x")
				return nil
			}, concurrency.WithAbortContext(soon(t)))
			if err != nil {
				t.Errorf("software transactional memory: %v", err)
			}
		}()
	}
	wg.Wait()
	wantPairs(t, "five increments", get(t, c, p+"n"), p, "n=xxxxx")
}

// The client turns the errors it knows by their code and text into its own.
func TestErrors(t *testing.T) {
	c, p := connect(t), prefix(t)
	_, err := c.Put(soon(t), "", "x")
	wantError(t, "put without a key", err, rpctypes.ErrEmptyKey)
	_, err = c.Put(soon(t), p, "x", clientv3.WithLease(4711))
	wantError(t, "put with an unknown lease", err, rpctypes.ErrLeaseNotFound)
	_, err = c.Get(soon(t), p, clientv3.WithRev(1<<60))
	wantError(t, "read in the future", err, rpctypes.ErrFutureRev)
	_, err = c.Txn(soon(t)).Then(clientv3.OpPut(p, "1"), clientv3.OpPut(p, "2")).Commit()
	wantError(t, "a key put twice", err, rpctypes.ErrDuplicateKey)
	var many []clientv3.Op
	for i := 0; i < 129; i++ {
		many = append(many, clientv3.OpGet(p))
	}
	_, err = c.Txn(soon(t)).Then(many...).Commit()
	wantError(t, "too many operations", err, rpctypes.ErrTooManyOps)
	_, err = c.Revoke(soon(t), 4711)
	wantError(t, "revoke of an unknown lease", err, rpctypes.ErrLeaseNotFound)

	unimplemented := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "code = Unimplemented") {
			t.Errorf("%s: %v, want Unimplemented", what, err)
		}
	}
	_, err = c.Compact(soon(t), 1)
	unimplemented("compaction", err)
	_, err = c.MemberAdd(soon(t), []string{"http://192.0.2.1:2380"})
	unimplemented("adding a member", err)
	_, err = c.AlarmList(soon(t))
	unimplemented("the list of alarms", err)

	if *user != "" {
		cfg := config(t)
		cfg.Password += "x"
		wrong, err := clientv3.New(cfg)
		if err == nil {
			wrong.Close()
		}
		wantError(t, "a wrong password", err, rpctypes.ErrAuthFailed)
	}
}

func TestMembersAndStatus(t *testing.T) {
	c := connect(t)
	members := must[*clientv3.MemberListResponse](t)(c.MemberList(soon(t)))
	known := make(map[uint64]bool)
	for _, m := range members.Members {
		known[m.ID] = true
	}
	for _, e := range c.Endpoints() {
		st := must[*clientv3.StatusResponse](t)(c.Status(soon(t), e))
		if !known[st.Header.MemberId] || !known[st.Leader] || st.Version == "" || st.RaftTerm == 0 {
			t.Errorf("status of %s: %+v, members %+v", e, st, members.Members)
		}
	}
}

// follow collects the changes a watch reports.
type follow struct {
	t      *testing.T
	ch     clientv3.WatchChan
	last   int64 // revision
	events []string
}

// until waits until n changes have come.
func (f *follow) until(n int, prefix string) string {
	f.t.Helper()
	deadline := time.After(2 * callTimeout)
	for len(f.events) < n {
		select {
		case r, open := <-f.ch:
			if !open || r.Err() != nil {
				f.t.Fatalf("the watch ended after %q: %v", f.events, r.Err())
			}
			for _, e := range r.Events {
				if e.Kv.ModRevision < f.last {
					f.t.Errorf("revision %d comes after %d", e.Kv.ModRevision, f.last)
				}
				f.last = e.Kv.ModRevision
				text := e.Type.String() + " " + strings.TrimPrefix(string(e.Kv.Key), prefix) + "=" + string(e.Kv.Value)
				if e.PrevKv != nil {
					text += " was " + string(e.PrevKv.Value)
				}
				f.events = append(f.events, text)
			}
		case <-deadline:
			f.t.Fatalf("%d changes were reported, want %d: %q", len(f.events), n, f.events)
		}
	}
	return strings.Join(f.events, ", ")
}

func TestWatches(t *testing.T) {
	c, p := connect(t), prefix(t)
	ctx, cancel := context.WithCancel(clientv3.WithRequireLeader(context.Background()))
	defer cancel()

	live := c.Watch(ctx, p, clientv3.WithPrefix(), clientv3.WithPrevKV(), clientv3.WithCreatedNotify())
	if r := <-live; !r.Created {
		t.Fatalf("the first message of a watch: %+v", r)
	}
	deletes := &follow{t: t, ch: c.Watch(ctx, p+"a", clientv3.WithFilterPut())}
	first := put(t, c, p+"a", "1").Header.Revision
	put(t, c, p+"a", "2")
	must[*clientv3.DeleteResponse](t)(c.Delete(soon(t), p+"a"))
	must[*clientv3.TxnResponse](t)(c.Txn(soon(t)).Then(clientv3.OpPut(p+"x", "1"), clientv3.OpPut(p+"y", "1")).Commit())

	changes := []string{"PUT a=1", "PUT a=2 was 1", "DELETE a= was 2", "PUT x=1", "PUT y=1"}
	want := strings.Join(changes, ", ")
	if got := (&follow{t: t, ch: live}).until(5, p); got != want {
		t.Errorf("a watch of a prefix reports %s\nwant %s", got, want)
	}
	past := &follow{t: t, ch: c.Watch(ctx, p, clientv3.WithPrefix(), clientv3.WithPrevKV(), clientv3.WithRev(first+1))}
	if got, want := past.until(4, p), strings.Join(changes[1:], ", "); got != want {
		t.Errorf("a watch from the past reports %s\nwant %s", got, want)
	}
	if got := deletes.until(1, p); got != "DELETE a=" {
		t.Errorf("a watch of deletes reports %s", got)
	}

	// A progress report says how far the watches have come.
	if err := c.RequestProgress(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-live:
		if !r.IsProgressNotify() || r.Header.Revision < first+3 {
			t.Errorf("instead of progress: %+v", r)
		}
	case <-time.After(callTimeout):
		t.Error("progress was not reported")
	}
	cancel()
	for range live {
	}
}

func TestLeases(t *testing.T) {
	c, p := connect(t), prefix(t)
	granted := must[*clientv3.LeaseGrantResponse](t)(c.Grant(soon(t), 3))
	put(t, c, p+"kept", "x", clientv3.WithLease(granted.ID))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	alive := must[<-chan *clientv3.LeaseKeepAliveResponse](t)(c.KeepAlive(ctx, granted.ID))
	for end := time.After(8 * time.Second); end != nil; {
		select {
		case r, open := <-alive:
			if !open || r.TTL != 3 {
				t.Fatalf("keepalive: %+v", r)
			}
		case <-end:
			end = nil
		}
	}
	left := must[*clientv3.LeaseTimeToLiveResponse](t)(c.TimeToLive(soon(t), granted.ID, clientv3.WithAttachedKeys()))
	if left.TTL < 0 || left.GrantedTTL != 3 || len(left.Keys) != 1 || string(left.Keys[0]) != p+"kept" {
		t.Errorf("time to live: %+v", left)
	}

	other := must[*clientv3.LeaseGrantResponse](t)(c.Grant(soon(t), 600))
	put(t, c, p+"revoked", "x", clientv3.WithLease(other.ID))
	leases := must[*clientv3.LeaseLeasesResponse](t)(c.Leases(soon(t)))
	found := false
	for _, l := range leases.Leases {
		found = found || l.ID == other.ID
	}
	if !found {
		t.Errorf("lease %d is not among %+v", other.ID, leases.Leases)
	}
	must[*clientv3.LeaseRevokeResponse](t)(c.Revoke(soon(t), other.ID))
	wantPairs(t, "a revoked lease", get(t, c, p+"revoked"), p, "")

	// Without keepalives it expires.
	cancel()
	watch := &follow{t: t, ch: c.Watch(timeout(t, 2*callTimeout), p+"kept",
		clientv3.WithRev(granted.Revision), clientv3.WithFilterPut())}
	if got := watch.until(1, p); got != "DELETE kept=" {
		t.Errorf("an expired lease: %s", got)
	}
	_, err := c.KeepAliveOnce(soon(t), granted.ID)
	wantError(t, "keepalive of an expired lease", err, rpctypes.ErrLeaseNotFound)
}

func TestUsersAndRoles(t *testing.T) {
	if !*manage {
		t.Skip("it has to be asked for with -auth")
	}
	c, p := connect(t), prefix(t)
	mustUsers := must[*clientv3.AuthUserListResponse](t)
	if r := mustUsers(c.UserList(soon(t))); len(r.Users) > 0 {
		t.Fatalf("there are users already: %v", r.Users)
	}
	check := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	_, err := c.AuthEnable(soon(t))
	wantError(t, "enable without root", err, rpctypes.ErrRootUserNotExist)
	// The client that manages them must go on working once they are enabled,
	// so root gets no part in this but to be there.
	_, err = c.UserAddWithOptions(soon(t), "root", "", &clientv3.UserAddOptions{NoPassword: true})
	check("add root", err)
	_, err = c.UserGrantRole(soon(t), "root", "root")
	check("grant root", err)
	t.Cleanup(func() {
		_, err := c.AuthDisable(soon(t))
		check("disable", err)
		for _, name := range []string{"root", "reader"} {
			c.UserDelete(soon(t), name)
		}
		c.RoleDelete(soon(t), "reader")
	})

	_, err = c.RoleAdd(soon(t), "reader")
	check("add a role", err)
	_, err = c.RoleAdd(soon(t), "reader")
	wantError(t, "add it again", err, rpctypes.ErrRoleAlreadyExist)
	_, err = c.RoleGrantPermission(soon(t), "reader", p, clientv3.GetPrefixRangeEnd(p), clientv3.PermissionType(clientv3.PermRead))
	check("grant a permission", err)
	_, err = c.UserAdd(soon(t), "reader", "reader-secret")
	check("add a user", err)
	_, err = c.UserAdd(soon(t), "reader", "reader-secret")
	wantError(t, "add it again", err, rpctypes.ErrUserAlreadyExist)
	_, err = c.UserGrantRole(soon(t), "nobody", "reader")
	wantError(t, "grant to a user that is not there", err, rpctypes.ErrUserNotFound)
	_, err = c.UserGrantRole(soon(t), "reader", "reader")
	check("grant the role", err)
	if r := mustUsers(c.UserList(soon(t))); strings.Join(r.Users, " ") != "reader root" {
		t.Errorf("users: %v", r.Users)
	}
	role := must[*clientv3.AuthRoleGetResponse](t)(c.RoleGet(soon(t), "reader"))
	if len(role.Perm) != 1 || string(role.Perm[0].Key) != p || role.Perm[0].PermType != clientv3.PermRead {
		t.Errorf("permissions: %v", role.Perm)
	}
	_, err = c.AuthEnable(soon(t))
	check("enable", err)
	put(t, c, p+"a", "1")

	// The members learn of it one after the other.
	var reader *clientv3.Client
	eventually(t, "the user can log in on every member", func() bool {
		for _, endpoint := range strings.Split(*endpoints, ",") {
			cfg := config(t)
			cfg.Endpoints, cfg.Username, cfg.Password = []string{endpoint}, "reader", "reader-secret"
			one, err := clientv3.New(cfg)
			if err != nil {
				return false
			}
			one.Close()
		}
		return true
	})
	reader = connectAs(t, "reader", "reader-secret")
	wantPairs(t, "a permitted read", get(t, reader, p, clientv3.WithPrefix()), p, "a=1")
	_, err = reader.Get(soon(t), "elsewhere")
	wantError(t, "a read elsewhere", err, rpctypes.ErrPermissionDenied)
	_, err = reader.Put(soon(t), p+"a", "2")
	wantError(t, "a write", err, rpctypes.ErrPermissionDenied)
	_, err = reader.UserList(soon(t))
	wantError(t, "asking for the users", err, rpctypes.ErrPermissionDenied)

	watching := reader.Watch(timeout(t, 2*callTimeout), p, clientv3.WithPrefix(), clientv3.WithCreatedNotify())
	if r := <-watching; !r.Created {
		t.Fatalf("watch: %+v", r)
	}
	_, err = c.UserRevokeRole(soon(t), "reader", "reader")
	check("revoke the role", err)
	r, open := <-watching
	if open && !r.Canceled {
		t.Errorf("a watch after the role was revoked: %+v", r)
	}
	eventually(t, "reads are refused", func() bool {
		_, err := reader.Get(soon(t), p+"a")
		return errors.Is(err, rpctypes.ErrPermissionDenied)
	})
}

// contend has several clients take a lock in turn until they are told to
// stop, and returns the number of times it was taken.
func contend(t *testing.T, p string, stop <-chan struct{}) (taken *atomic.Int64, wait func()) {
	taken = new(atomic.Int64)
	var inside atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		c := connect(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				session, err := concurrency.NewSession(c, concurrency.WithTTL(20))
				if err != nil {
					t.Logf("no session: %v", err)
				}
				for err == nil {
					select {
					case <-stop:
						session.Close()
						return
					default:
					}
					err = lockOnce(t, session, p, &inside, taken)
				}
				t.Logf("a client starts again: %v", err)
				if session != nil {
					session.Close()
				}
				select {
				case <-stop:
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
		}()
	}
	return taken, wg.Wait
}

func lockOnce(t *testing.T, session *concurrency.Session, p string, inside, taken *atomic.Int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*callTimeout)
	defer cancel()
	mutex := concurrency.NewMutex(session, p)
	if err := mutex.Lock(ctx); err != nil {
		return err
	}
	if n := inside.Add(1); n != 1 {
		select {
		case <-session.Done(): // it was lost, and the client told
		default:
			t.Errorf("%d clients hold the lock", n)
		}
	}
	time.Sleep(20 * time.Millisecond)
	inside.Add(-1)
	taken.Add(1)
	return mutex.Unlock(ctx)
}

func TestLocks(t *testing.T) {
	p := prefix(t)
	stop := make(chan struct{})
	taken, wait := contend(t, p, stop)
	eventually(t, "the lock to be taken in turn", func() bool { return taken.Load() >= 20 })

	first := must[*concurrency.Session](t)(concurrency.NewSession(connect(t)))
	second := must[*concurrency.Session](t)(concurrency.NewSession(connect(t)))
	close(stop)
	wait()
	held := concurrency.NewMutex(first, p+"try")
	if err := held.Lock(soon(t)); err != nil {
		t.Fatal(err)
	}
	wantError(t, "a lock that is held", concurrency.NewMutex(second, p+"try").TryLock(soon(t)), concurrency.ErrLocked)
	// The end of the session gives up the lock.
	first.Close()
	if err := concurrency.NewMutex(second, p+"try").Lock(soon(t)); err != nil {
		t.Errorf("the lock of a session that has ended: %v", err)
	}
	second.Close()
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(4 * callTimeout); !is(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// candidates stands two clients for election.  between runs while the first
// is elected, which it has to survive.
func candidates(t *testing.T, between func()) {
	p := prefix(t)
	one := must[*concurrency.Session](t)(concurrency.NewSession(connect(t), concurrency.WithTTL(20)))
	two := must[*concurrency.Session](t)(concurrency.NewSession(connect(t), concurrency.WithTTL(20)))
	defer one.Close()
	defer two.Close()
	first, second := concurrency.NewElection(one, p), concurrency.NewElection(two, p)
	if err := first.Campaign(soon(t), "one"); err != nil {
		t.Fatal(err)
	}
	ctx := timeout(t, 8*callTimeout)
	elected := make(chan error, 1)
	go func() { elected <- second.Campaign(ctx, "two") }()

	observer := concurrency.NewElection(one, p)
	seen := observer.Observe(ctx)
	next := func(want string) {
		t.Helper()
		for {
			select {
			case r, open := <-seen:
				if !open {
					t.Fatal("the observer ended")
				}
				if string(r.Kvs[0].Value) == want {
					return
				}
			case <-time.After(4 * callTimeout):
				t.Fatalf("the observer does not see %q", want)
			}
		}
	}
	next("one")
	between()
	select {
	case err := <-elected:
		t.Fatalf("the second candidate is elected too: %v", err)
	default:
	}
	eventually(t, "the first candidate to be named", func() bool {
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		r, err := second.Leader(ctx)
		return err == nil && string(r.Kvs[0].Value) == "one"
	})
	// A proclamation that has got no answer may have been carried out.
	eventually(t, "a proclamation", func() bool {
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		return first.Proclaim(ctx, "one again") == nil
	})
	next("one again")
	if err := first.Resign(soon(t)); err != nil {
		t.Fatal(err)
	}
	if err := <-elected; err != nil {
		t.Fatalf("the second candidate: %v", err)
	}
	next("two")
}

func TestElections(t *testing.T) { candidates(t, func() {}) }

var answers = bufio.NewReader(os.Stdin)

// ask has the program that runs this one do something to the cluster.
func ask(t *testing.T, what string) {
	t.Helper()
	fmt.Printf("\n@%s\n", what)
	answer, err := answers.ReadString('\n')
	if answer = strings.TrimSpace(answer); err != nil || answer != "done" {
		t.Fatalf("%s: %q, %v", what, answer, err)
	}
}

// The changes of leader: a transfer, and the crash of the leader, which comes
// back later.
func eachChange(t *testing.T, test func(t *testing.T, change func())) {
	if !*control {
		t.Skip("run without -control")
	}
	t.Run("transfer", func(t *testing.T) {
		test(t, func() { ask(t, "transfer") })
	})
	t.Run("crash", func(t *testing.T) {
		restarted := false
		restart := func() {
			if !restarted {
				restarted = true
				ask(t, "restart")
			}
		}
		defer restart()
		test(t, func() {
			ask(t, "crash")
			time.Sleep(2 * time.Second)
			restart()
		})
	})
}

// While the leader changes no acknowledged write is lost, a watch reports each
// write once and in order, and a lease that is kept alive lives on.
func TestWritesAndWatchesAcrossLeaderChange(t *testing.T) {
	eachChange(t, func(t *testing.T, change func()) {
		c, p := connect(t), prefix(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		lease := must[*clientv3.LeaseGrantResponse](t)(c.Grant(soon(t), 20))
		alive := must[<-chan *clientv3.LeaseKeepAliveResponse](t)(c.KeepAlive(ctx, lease.ID))
		lost := make(chan struct{})
		go func() {
			for range alive {
			}
			close(lost)
		}()
		put(t, c, p+"leased", "x", clientv3.WithLease(lease.ID))
		start := get(t, c, p).Header.Revision

		var mu sync.Mutex
		reported := make(map[string]int)
		var last int64
		watched := make(chan struct{})
		go func() {
			defer close(watched)
			for r := range c.Watch(clientv3.WithRequireLeader(ctx), p+"w/", clientv3.WithPrefix(), clientv3.WithRev(start+1)) {
				if err := r.Err(); err != nil {
					// A stream that needs a leader ends without one; what
					// follows is in the next one.
					t.Logf("the watch ended: %v", err)
					return
				}
				mu.Lock()
				for _, e := range r.Events {
					if e.Kv.ModRevision <= last {
						t.Errorf("revision %d is reported after %d", e.Kv.ModRevision, last)
					}
					last = e.Kv.ModRevision
					reported[string(e.Kv.Key)]++
				}
				mu.Unlock()
			}
		}()

		var acked []string
		var count atomic.Int64
		stop, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				key := fmt.Sprintf("%sw/%06d", p, n)
				ctx, cancel := context.WithTimeout(ctx, callTimeout)
				if _, err := c.Put(ctx, key, "x"); err == nil {
					acked = append(acked, key)
					count.Add(1)
				}
				cancel()
			}
		}()
		more := func() {
			t.Helper()
			before := count.Load()
			eventually(t, "more writes", func() bool { return count.Load() >= before+50 })
		}
		more()
		change()
		more()
		close(stop)
		<-stopped

		present := make(map[string]bool)
		r := get(t, c, p+"w/", clientv3.WithPrefix())
		for _, kv := range r.Kvs {
			present[string(kv.Key)] = true
		}
		for _, key := range acked {
			if !present[key] {
				t.Errorf("the acknowledged write of %s is lost", key)
			}
		}
		select {
		case <-lost:
			t.Error("the keepalives ended")
		default:
		}
		if len(get(t, c, p+"leased").Kvs) != 1 {
			t.Error("the lease expired although it was kept alive")
		}

		// A watch that was cut off goes on where it was.
		select {
		case <-watched:
			mu.Lock()
			from := max(last, start) + 1
			mu.Unlock()
			go func() {
				for r := range c.Watch(ctx, p+"w/", clientv3.WithPrefix(), clientv3.WithRev(from)) {
					mu.Lock()
					for _, e := range r.Events {
						reported[string(e.Kv.Key)]++
					}
					mu.Unlock()
				}
			}()
		default:
		}
		eventually(t, "the watch to report everything", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(reported) >= len(r.Kvs)
		})
		mu.Lock()
		defer mu.Unlock()
		for key, n := range reported {
			if n != 1 || !present[key] {
				t.Errorf("%s was reported %d times, and is it present: %v", key, n, present[key])
			}
		}
	})
}

func TestLocksAcrossLeaderChange(t *testing.T) {
	eachChange(t, func(t *testing.T, change func()) {
		stop := make(chan struct{})
		taken, wait := contend(t, prefix(t), stop)
		more := func() {
			t.Helper()
			before := taken.Load()
			eventually(t, "the lock to be taken again", func() bool { return taken.Load() >= before+10 })
		}
		more()
		change()
		more()
		close(stop)
		wait()
	})
}

func TestElectionsAcrossLeaderChange(t *testing.T) {
	eachChange(t, candidates)
}
