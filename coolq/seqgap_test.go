package coolq

import (
	"errors"
	"fmt"
	"os"
	"path"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ovler-Young/MiraiGo/client/pb/msg"
	"github.com/Ovler-Young/MiraiGo/message"
	"github.com/RomiChan/protobuf/proto"
	"golang.org/x/time/rate"
)

type seqKey struct{ group, seq int64 }

// fakeQQ stands in for the server history, the latest seq of each group, the
// store and the receive path.
type fakeQQ struct {
	mu        sync.Mutex
	history   map[seqKey]*message.GroupMessage
	latest    map[int64]int64
	store     map[seqKey]bool
	dir       string
	fail      bool
	requests  [][3]int64 // group, begin, end
	delivered []int64
}

func newFakeQQ(t *testing.T) *fakeQQ {
	return &fakeQQ{history: map[seqKey]*message.GroupMessage{}, latest: map[int64]int64{}, store: map[seqKey]bool{}, dir: t.TempDir()}
}

func groupMsg(group, seq int64) *message.GroupMessage {
	return &message.GroupMessage{Id: int32(seq), GroupCode: group, Sender: &message.Sender{Uin: 10}}
}

// fragmentedMsg is a long message rebuilt from pkgNum fragments; it carries
// the seq of its first fragment.
func fragmentedMsg(group, seq int64, pkgNum int32) *message.GroupMessage {
	m := groupMsg(group, seq)
	m.OriginalObject = &msg.Message{Content: &msg.ContentHead{PkgNum: proto.Some(pkgNum)}}
	return m
}

func (q *fakeQQ) onServer(ms ...*message.GroupMessage) {
	for _, m := range ms {
		q.history[seqKey{m.GroupCode, int64(m.Id)}] = m
	}
}

func (q *fakeQQ) filler() *seqGapFiller {
	return &seqGapFiller{
		groups:  map[int64]*groupSeqState{},
		dir:     q.dir,
		wait:    50 * time.Millisecond,
		limiter: rate.NewLimiter(rate.Inf, 1),
		stored: func(group, seq int64) bool {
			q.mu.Lock()
			defer q.mu.Unlock()
			return q.store[seqKey{group, seq}]
		},
		fetch: func(group, begin, end int64) ([]*message.GroupMessage, error) {
			q.mu.Lock()
			defer q.mu.Unlock()
			q.requests = append(q.requests, [3]int64{group, begin, end})
			if q.fail {
				return nil, errors.New("packet timed out")
			}
			var ms []*message.GroupMessage
			for s := begin; s <= end; s++ {
				if m := q.history[seqKey{group, s}]; m != nil {
					ms = append(ms, m)
				}
			}
			return ms, nil
		},
		lastSeq: func(group int64) (int64, error) {
			q.mu.Lock()
			defer q.mu.Unlock()
			return q.latest[group], nil
		},
		deliver: q.deliver,
	}
}

func (q *fakeQQ) deliver(m *message.GroupMessage) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.store[seqKey{m.GroupCode, int64(m.Id)}] = true
	q.delivered = append(q.delivered, int64(m.Id))
	return true
}

// push does what groupMessageEvent does with a pushed message.
func (q *fakeQQ) push(f *seqGapFiller, m *message.GroupMessage) {
	if f.pushed(m) {
		q.deliver(m)
	}
}

// records lists the gaps recorded on disk.
func (q *fakeQQ) records(t *testing.T) (names []string) {
	t.Helper()
	files, err := os.ReadDir(q.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		names = append(names, file.Name())
	}
	return names
}

func checkSeqs(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func TestSeqGapFillsExactlyTheMissingSeqs(t *testing.T) {
	q := newFakeQQ(t)
	for s := int64(1); s <= 10; s++ {
		q.onServer(groupMsg(1, s))
	}
	f := q.filler()
	q.push(f, groupMsg(1, 3))
	q.push(f, groupMsg(1, 7))
	q.push(f, groupMsg(1, 8))
	f.running.Wait()

	checkSeqs(t, "requests", q.requests, [][3]int64{{1, 4, 6}})
	checkSeqs(t, "delivered", q.delivered, []int64{3, 7, 8, 4, 5, 6})
}

func TestSeqGapLatePushIsNotDuplicated(t *testing.T) {
	q := newFakeQQ(t)
	for s := int64(1); s <= 10; s++ {
		q.onServer(groupMsg(1, s))
	}
	f := q.filler()
	q.push(f, groupMsg(1, 3))
	q.push(f, groupMsg(1, 6))
	q.push(f, groupMsg(1, 4)) // arrives out of order while the fill waits
	q.push(f, groupMsg(1, 6)) // the same push twice
	f.running.Wait()
	q.push(f, groupMsg(1, 5)) // arrives after the fill delivered it

	checkSeqs(t, "requests", q.requests, [][3]int64{{1, 4, 5}})
	checkSeqs(t, "delivered", q.delivered, []int64{3, 6, 4, 5})
}

func TestSeqGapFragmentedMessage(t *testing.T) {
	q := newFakeQQ(t)
	q.onServer(groupMsg(1, 1), groupMsg(1, 2), fragmentedMsg(1, 3, 3), groupMsg(1, 6), groupMsg(1, 7))
	f := q.filler()

	// A long message in seqs 3-5 followed by seq 6 is no gap.
	q.push(f, groupMsg(1, 2))
	q.push(f, fragmentedMsg(1, 3, 3))
	q.push(f, groupMsg(1, 6))
	f.running.Wait()
	checkSeqs(t, "requests", q.requests, [][3]int64(nil))

	// The history returns the long message for a gap that holds its first
	// fragment; it was pushed late, during the wait, and is not sent again.
	q = newFakeQQ(t)
	q.onServer(groupMsg(1, 1), groupMsg(1, 2), fragmentedMsg(1, 3, 3), groupMsg(1, 6))
	f = q.filler()
	q.push(f, groupMsg(1, 1))
	q.push(f, groupMsg(1, 6))
	q.push(f, fragmentedMsg(1, 3, 3))
	f.running.Wait()
	checkSeqs(t, "requests", q.requests, [][3]int64{{1, 2, 5}})
	checkSeqs(t, "delivered", q.delivered, []int64{1, 6, 3, 2})
}

func TestSeqGapAfterRestartUsesTheStore(t *testing.T) {
	q := newFakeQQ(t)
	for s := int64(1); s <= 10; s++ {
		q.onServer(groupMsg(1, s), groupMsg(2, s))
	}
	// The previous run received seqs 1-5 of group 1 and 1-4 of group 2.
	for s := int64(1); s <= 5; s++ {
		q.store[seqKey{1, s}] = true
		q.store[seqKey{2, s}] = s <= 4
	}
	q.latest[1] = 9
	q.latest[2] = 7 // group 2 stays quiet after the restart
	q.latest[3] = 5 // group 3 has nothing stored: no fill
	f := q.filler()
	q.push(f, groupMsg(1, 9))
	f.sweep([]int64{1, 2, 3})
	f.running.Wait()

	sort.Slice(q.requests, func(i, j int) bool { return q.requests[i][0] < q.requests[j][0] })
	checkSeqs(t, "requests", q.requests, [][3]int64{{1, 6, 8}, {2, 5, 7}})
	checkSeqs(t, "delivered", len(q.delivered), 7)
	for _, k := range []seqKey{{1, 6}, {1, 7}, {1, 8}, {1, 9}, {2, 5}, {2, 6}, {2, 7}} {
		if !q.store[k] {
			t.Errorf("group %v seq %v not delivered", k.group, k.seq)
		}
	}
}

func TestSeqGapRequestCap(t *testing.T) {
	q := newFakeQQ(t)
	for s := int64(1); s <= 1000; s++ {
		q.onServer(groupMsg(1, s))
	}
	q.store[seqKey{1, 1}] = true
	f := q.filler()
	q.push(f, groupMsg(1, 1000)) // gap 2-999 after a restart
	f.running.Wait()

	if len(q.requests) != seqGapMaxRequests {
		t.Fatalf("%d requests, want %d", len(q.requests), seqGapMaxRequests)
	}
	checkSeqs(t, "first request", q.requests[0], [3]int64{1, 800, 819})
	checkSeqs(t, "last request", q.requests[9], [3]int64{1, 980, 999})
	checkSeqs(t, "delivered", len(q.delivered), 201)

	// Failed requests count against the cap too.
	q = newFakeQQ(t)
	q.fail = true
	f = q.filler()
	q.push(f, groupMsg(1, 1))
	q.push(f, groupMsg(1, 5))
	f.running.Wait()
	checkSeqs(t, "requests", len(q.requests), seqGapMaxRequests)
	checkSeqs(t, "delivered", q.delivered, []int64{1, 5})
	checkSeqs(t, "records", q.records(t), []string(nil)) // given up, not kept
}

func TestSeqGapResumesAfterRestart(t *testing.T) {
	for _, c := range []struct {
		name string
		stop func(f *seqGapFiller, stopped chan struct{}) // where the first run stops
	}{
		{"stopped during the wait", func(f *seqGapFiller, stopped chan struct{}) {
			f.wait = time.Hour
			close(stopped)
		}},
		{"stopped in the middle of a fill", func(f *seqGapFiller, stopped chan struct{}) {
			deliver := f.deliver
			f.deliver = func(m *message.GroupMessage) bool {
				if m.Id == 5 {
					close(stopped)
					select {}
				}
				return deliver(m)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQQ(t)
			for s := int64(1); s <= 10; s++ {
				q.onServer(groupMsg(1, s))
			}
			f, stopped := q.filler(), make(chan struct{})
			c.stop(f, stopped)
			q.push(f, groupMsg(1, 3))
			newer := groupMsg(1, 7)
			f.pushed(newer)
			// Once seq 7 is stored, a restart does not look below it.
			checkSeqs(t, "records before the newer message is stored", q.records(t), []string{"1-4-6"})
			q.deliver(newer)
			<-stopped

			if err := os.WriteFile(path.Join(q.dir, "0-broken"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			q.latest[1] = 9
			f = q.filler()
			f.resume()
			f.sweep([]int64{1})
			f.running.Wait()

			sort.Slice(q.delivered, func(i, j int) bool { return q.delivered[i] < q.delivered[j] })
			checkSeqs(t, "delivered", q.delivered, []int64{3, 4, 5, 6, 7, 8, 9})
			checkSeqs(t, "records", q.records(t), []string{"0-broken"})
		})
	}
}

func TestSeqGapSkipsListedGroups(t *testing.T) {
	q := newFakeQQ(t)
	for _, group := range []int64{1, 2} {
		for s := int64(1); s <= 10; s++ {
			q.onServer(groupMsg(group, s))
		}
		// The previous run stored seq 4 and left the gap 2-3 open.
		q.store[seqKey{group, 4}] = true
		q.latest[group] = 6
		if err := os.WriteFile(path.Join(q.dir, fmt.Sprintf("%d-2-3", group)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f := q.filler()
	f.skip = map[int64]bool{1: true}
	var asked []int64
	lastSeq := f.lastSeq
	f.lastSeq = func(group int64) (int64, error) {
		asked = append(asked, group)
		return lastSeq(group)
	}
	noRecord := func(after string) {
		t.Helper()
		for _, name := range q.records(t) {
			if strings.HasPrefix(name, "1-") {
				t.Errorf("record %v of the listed group after %v", name, after)
			}
		}
	}

	f.resume()
	noRecord("resume")
	f.sweep([]int64{1, 2})
	noRecord("sweep")
	q.push(f, groupMsg(1, 9))
	noRecord("a seq jump")
	q.push(f, groupMsg(2, 9))
	f.running.Wait()

	checkSeqs(t, "groups asked for their last seq", asked, []int64{2})
	sort.Slice(q.requests, func(i, j int) bool { return q.requests[i][1] < q.requests[j][1] })
	checkSeqs(t, "requests", q.requests, [][3]int64{{2, 2, 3}, {2, 5, 6}, {2, 7, 8}})
	sort.Slice(q.delivered, func(i, j int) bool { return q.delivered[i] < q.delivered[j] })
	checkSeqs(t, "delivered", q.delivered, []int64{2, 3, 5, 6, 7, 8, 9, 9})
	if !q.store[seqKey{1, 9}] {
		t.Error("pushed message of the listed group not delivered")
	}
}
