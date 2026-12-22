package coolq

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/Ovler-Young/MiraiGo/message"
	log "github.com/sirupsen/logrus"
	"golang.org/x/time/rate"

	"github.com/Ovler-Young/go-cqhttp/db"
	"github.com/Ovler-Young/go-cqhttp/internal/base"
)

// Every group message has a per-group seq that the server raises by one per
// message (a long message sent in N fragments takes N seqs). When a pushed
// message's seq jumps past the last one seen, the messages in between were not
// pushed to this client, for example while it restarted or reconnected. They
// are fetched from the group history and handled like pushed messages. A gap is
// kept on disk until its fill ends, because a restart looks only above the
// newest stored seq and would not find it again.
const (
	// Pushes are decoded concurrently and may arrive out of order, so a gap is
	// fetched only after the pushes still in flight had time to arrive.
	seqGapWait = 5 * time.Second
	// Seqs asked for in one history request.
	seqGapChunk = 20
	// History requests spent on one gap; the newest seqs of a larger gap are
	// fetched and the rest is logged as not filled.
	seqGapMaxRequests = 10
	// Seqs looked up in the store, going back from a group's first message
	// after start, to find the last message the previous run received.
	seqLookback = 1000
	// Handled seqs remembered below a group's last seq.
	seqClaimWindow = 2048
)

type groupSeqState struct {
	mu      sync.Mutex
	last    int64              // highest seq seen, 0 while unknown
	claimed map[int64]struct{} // seqs handled (or being handled) in this run
}

type seqGapFiller struct {
	mu     sync.Mutex
	groups map[int64]*groupSeqState

	skip map[int64]bool // groups whose gaps are not filled

	dir     string // holds an empty file named group-from-to for each open gap
	wait    time.Duration
	limiter *rate.Limiter // shared by every history and group info request

	stored  func(group, seq int64) bool
	fetch   func(group, begin, end int64) ([]*message.GroupMessage, error)
	lastSeq func(group int64) (int64, error)
	deliver func(m *message.GroupMessage) bool

	running sync.WaitGroup
}

func newSeqGapFiller(bot *CQBot) *seqGapFiller {
	skip := map[int64]bool{}
	for _, group := range base.SkipGapFillGroups {
		skip[group] = true
	}
	return &seqGapFiller{
		groups:  map[int64]*groupSeqState{},
		skip:    skip,
		dir:     "data/seqgaps",
		wait:    seqGapWait,
		limiter: rate.NewLimiter(rate.Every(time.Second), 1),
		stored:  storedGroupMessage,
		fetch:   bot.Client.GetGroupMessages,
		lastSeq: func(group int64) (int64, error) {
			info, err := bot.Client.GetGroupInfo(group)
			if err != nil {
				return 0, err
			}
			return info.LastMsgSeq, nil
		},
		deliver: func(m *message.GroupMessage) bool {
			if m.Sender != nil && m.Sender.Uin == bot.Client.Uin && !base.ReportSelfMessage {
				return false
			}
			bot.handleGroupMessage(bot.Client, m)
			return true
		},
	}
}

// storedGroupMessage reports whether the store holds this group's message seq.
// The store key is a 32-bit hash, so the stored row is checked to be this one.
func storedGroupMessage(group, seq int64) bool {
	m, err := db.GetGroupMessageByGlobalID(db.ToGlobalID(group, int32(seq)))
	return err == nil && m != nil && m.GroupCode == group &&
		m.Attribute != nil && int64(m.Attribute.MessageSeq) == seq
}

func (f *seqGapFiller) state(group int64) *groupSeqState {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.groups[group]
	if st == nil {
		st = &groupSeqState{claimed: map[int64]struct{}{}}
		f.groups[group] = st
	}
	return st
}

// claim marks seq as handled; false if it already was. st.mu must be held.
func (st *groupSeqState) claim(seq int64) bool {
	if _, ok := st.claimed[seq]; ok {
		return false
	}
	st.claimed[seq] = struct{}{}
	if len(st.claimed) > 2*seqClaimWindow {
		for s := range st.claimed {
			if s < st.last-seqClaimWindow {
				delete(st.claimed, s)
			}
		}
	}
	return true
}

// lookback returns the newest stored seq at or below from, 0 if none is
// within seqLookback seqs.
func (f *seqGapFiller) lookback(group, from int64) int64 {
	for s := from; s > 0 && s > from-seqLookback; s-- {
		if f.stored(group, s) {
			return s
		}
	}
	return 0
}

// pushed records a pushed message and schedules a fill if its seq jumped.
// It reports whether the message still has to be handled: false when the
// same seq was already handled, by an earlier push or by a fill.
func (f *seqGapFiller) pushed(m *message.GroupMessage) bool {
	lo := int64(m.Id)
	hi := lo
	if o := m.OriginalObject; o != nil && o.Content != nil && o.Content.PkgNum.Unwrap() > 1 {
		hi += int64(o.Content.PkgNum.Unwrap()) - 1
	}
	st := f.state(m.GroupCode)
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.claim(lo) {
		return false
	}
	if st.last == 0 {
		st.last = f.lookback(m.GroupCode, lo-1)
	}
	if st.last != 0 && lo > st.last+1 {
		f.schedule(m.GroupCode, st.last+1, lo-1)
	}
	if hi > st.last {
		st.last = hi
	}
	return true
}

// sweep asks for the last seq of each group once and fills what the store
// lacks, so a group that stays quiet after a restart is filled too.
func (f *seqGapFiller) sweep(groups []int64) {
	for _, group := range groups {
		if f.skip[group] {
			continue
		}
		if f.limiter.Wait(context.Background()) != nil {
			return
		}
		latest, err := f.lastSeq(group)
		if err != nil {
			log.Debugf("获取群 %v 最新消息序号失败: %v", group, err)
			continue
		}
		st := f.state(group)
		st.mu.Lock()
		if st.last == 0 {
			st.last = f.lookback(group, latest)
		}
		if st.last == 0 {
			st.last = latest
		}
		if latest > st.last {
			f.schedule(group, st.last+1, latest)
			st.last = latest
		}
		st.mu.Unlock()
	}
}

// resume schedules the gaps whose fill the previous run did not end.
func (f *seqGapFiller) resume() {
	_ = os.MkdirAll(f.dir, 0o755)
	records, err := os.ReadDir(f.dir)
	if err != nil {
		log.Warnf("消息序号缺口文件夹 %v 不可用, 重启后将不会继续补发: %v", f.dir, err)
	}
	for _, record := range records {
		var group, from, to int64
		if _, err := fmt.Sscanf(record.Name(), "%d-%d-%d", &group, &from, &to); err != nil {
			log.Warnf("跳过无法识别的消息序号缺口文件 %v: %v", record.Name(), err)
			continue
		}
		f.schedule(group, from, to)
	}
}

// schedule records a gap before it returns, so that the record is on disk
// before the message that revealed the gap is stored, and fills it later.
func (f *seqGapFiller) schedule(group, from, to int64) {
	record := path.Join(f.dir, fmt.Sprintf("%d-%d-%d", group, from, to))
	if f.skip[group] {
		_ = os.Remove(record) // left by a run that still filled this group
		return
	}
	if err := os.WriteFile(record, nil, 0o600); err != nil {
		log.Warnf("保存群 %v 消息序号缺口 %v-%v 失败, 重启后将不会继续补发: %v", group, from, to, err)
	}
	f.running.Add(1)
	go func() {
		defer f.running.Done()
		// Deferred, so that a gap whose fill panics is not tried at every start.
		defer func() { _ = os.Remove(record) }()
		time.Sleep(f.wait)
		f.fill(group, from, to)
	}()
}

// take claims a fetched message unless it was handled in this run or is in
// the store already.
func (f *seqGapFiller) take(group int64, m *message.GroupMessage) bool {
	st := f.state(group)
	st.mu.Lock()
	defer st.mu.Unlock()
	seq := int64(m.Id)
	if _, ok := st.claimed[seq]; ok || f.stored(group, seq) {
		return false
	}
	return st.claim(seq)
}

func (f *seqGapFiller) fill(group, from, to int64) {
	begin := from
	if to-from+1 > seqGapChunk*seqGapMaxRequests {
		begin = to - seqGapChunk*seqGapMaxRequests + 1
	}
	skipped := begin - 1
	fetched, delivered, requests, failed := 0, 0, 0, 0
	var lastErr error
	for begin <= to && requests < seqGapMaxRequests {
		end := begin + seqGapChunk - 1
		if end > to {
			end = to
		}
		if f.limiter.Wait(context.Background()) != nil {
			break
		}
		requests++
		msgs, err := f.fetch(group, begin, end)
		if err != nil {
			failed++
			lastErr = err
			continue
		}
		fetched += len(msgs)
		for _, m := range msgs {
			if m != nil && f.take(group, m) && f.deliver(m) {
				delivered++
			}
		}
		begin = end + 1
	}

	var b strings.Builder
	fmt.Fprintf(&b, "群 %v 消息序号缺口 %v-%v: 拉取 %v 条, 补发 %v 条, 请求 %v 次", group, from, to, fetched, delivered, requests)
	if skipped >= from {
		fmt.Fprintf(&b, ", 超出上限未补 %v-%v", from, skipped)
	}
	if begin <= to {
		fmt.Fprintf(&b, ", 未完成 %v-%v", begin, to)
	}
	if failed > 0 {
		fmt.Fprintf(&b, ", 失败 %v 次: %v", failed, lastErr)
	}
	if skipped >= from || begin <= to || failed > 0 {
		log.Warn(b.String())
	} else {
		log.Info(b.String())
	}
}
