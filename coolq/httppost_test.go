package coolq_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ovler-Young/MiraiGo/client"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/Ovler-Young/go-cqhttp/coolq"
	"github.com/Ovler-Young/go-cqhttp/global"
	"github.com/Ovler-Young/go-cqhttp/internal/base"
	"github.com/Ovler-Young/go-cqhttp/modules/servers"
	_ "github.com/Ovler-Young/go-cqhttp/server"
)

func receive(t *testing.T, ch <-chan string) string {
	select {
	case s := <-ch:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
		return ""
	}
}

func inTempDir(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(t.TempDir()))
	t.Cleanup(func() { _ = os.Chdir(wd) })
}

// startPoster starts a client that posts its events to url. The returned
// function dispatches an event, with more fields if given, and gives its JSON.
func startPoster(t *testing.T, url, retry string) func(typ string, fields ...any) string {
	var conf map[string]yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(fmt.Sprintf("http: {post: [{url: '%s', %s}]}", url, retry)), &conf))
	base.Servers = []map[string]yaml.Node{conf}
	bot := &coolq.CQBot{Client: &client.QQClient{Uin: 1}}
	servers.Run(bot)
	require.Eventually(t, func() bool { return bot.Reporters() == 1 }, 5*time.Second, time.Millisecond)

	sent, returned := make(chan string, 1), make(chan string, 1)
	bot.OnEventPush(func(e *coolq.Event) { sent <- strings.Clone(e.JSONString()) })
	return func(typ string, fields ...any) string {
		msg := global.MSG{"raw_message": typ, "message_id": 1}
		for i := 0; i < len(fields); i += 2 {
			msg[fields[i].(string)] = fields[i+1]
		}
		go func() {
			bot.DispatchEvent(typ, msg)
			returned <- typ
		}()
		if !strings.HasPrefix(typ, "meta_event") { // a heartbeat waits for its answer
			receive(t, returned)
		}
		return receive(t, sent)
	}
}

func eventFiles(t *testing.T) []string {
	files, err := filepath.Glob("data/events/*/*")
	require.NoError(t, err)
	return files
}

func TestHTTPPostKeepsUnansweredEvents(t *testing.T) {
	for _, c := range []struct {
		name, retry string
		attempts    int
	}{
		{"stopped while retrying", "max-retries: 70, retries-interval: 60000", 1},
		{"retries used up", "max-retries: 1, retries-interval: 1", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			inTempDir(t)
			var up atomic.Bool
			refused, got := make(chan string, 100), make(chan string, 100)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if !up.Load() {
					refused <- string(body)
					panic(http.ErrAbortHandler) // drops the connection without an answer
				}
				got <- string(body)
				w.WriteHeader(http.StatusInternalServerError) // any answer counts
			}))
			defer srv.Close()

			send := startPoster(t, srv.URL, c.retry)
			var want []string
			for i := 0; i < 5; i++ {
				want = append(want, send(fmt.Sprintf("message/group/%d", i)))
			}
			send("meta_event/heartbeat")
			for i := 0; i < (len(want)+1)*c.attempts; i++ {
				receive(t, refused)
			}
			files := eventFiles(t)
			require.Len(t, files, len(want))
			dir := filepath.Dir(files[0])
			require.NoError(t, os.WriteFile(filepath.Join(dir, "0-empty.json"), nil, 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "1-broken.json"), []byte(want[0][:20]), 0o600))

			up.Store(true)
			send = startPoster(t, srv.URL, c.retry)
			for _, body := range want {
				require.Equal(t, body, receive(t, got))
			}
			require.Equal(t, send("message/group/new"), receive(t, got))
			require.Eventually(t, func() bool { return len(eventFiles(t)) == 2 }, 5*time.Second, time.Millisecond,
				"only the broken files are left")
			require.Empty(t, got)
		})
	}
}

func TestHTTPPostKeepsPrivateChatInOrder(t *testing.T) {
	const held = `"held":true` // marks the events of the chat that waits
	for _, c := range []struct {
		name, retry    string
		restart, timer bool
	}{
		{name: "new message", retry: "max-retries: 1, retries-interval: 60000"},
		{name: "new message after a restart", retry: "max-retries: 1, retries-interval: 60000", restart: true},
		{name: "retry timer", retry: "max-retries: 1000, retries-interval: 20", timer: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			inTempDir(t)
			var refuse atomic.Value // events with this text get no answer
			refuse.Store("")
			refused, chat, others := make(chan string, 1000), make(chan string, 100), make(chan string, 100)
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				switch {
				case strings.Contains(string(body), refuse.Load().(string)):
					refused <- string(body)
					panic(http.ErrAbortHandler) // drops the connection without an answer
				case strings.Contains(string(body), held):
					chat <- string(body)
				default:
					others <- string(body)
				}
			}))
			defer srv.Close()

			send := startPoster(t, srv.URL, c.retry)
			sendRefused := func(typ string, fields ...any) string {
				body := send(typ, fields...)
				receive(t, refused)
				time.Sleep(50 * time.Millisecond) // for the client to notice
				return body
			}
			want := []string{
				sendRefused("message/private/friend", "user_id", 10001, "target_id", 1, "held", true),
				sendRefused("message_sent/private/friend", "user_id", 1, "target_id", 10001, "held", true),
				sendRefused("notice/friend_recall", "user_id", 10001, "held", true),
			}
			free := map[string]bool{sendRefused("message/private/friend", "user_id", 10002): true}
			if c.restart {
				free[sendRefused("message/group/normal", "user_id", 10001, "group_id", 5)] = true
			}

			refuse.Store(held)
			if c.restart {
				send = startPoster(t, srv.URL, c.retry)
			}
			free[send("message/private/friend", "user_id", 10002)] = true
			free[send("message/group/normal", "user_id", 10001, "group_id", 5)] = true
			for len(free) > 0 { // while the first chat still waits
				delete(free, receive(t, others))
			}

			refuse.Store("none")
			if !c.timer {
				want = append(want, send("message/private/friend", "user_id", 10001, "target_id", 1, "held", true))
			}
			for _, body := range want {
				require.Equal(t, body, receive(t, chat))
			}
			require.Eventually(t, func() bool { return len(eventFiles(t)) == 0 }, 5*time.Second, time.Millisecond)
			require.Empty(t, chat, "each arrives once")
		})
	}
}

func TestHTTPPostSlowAnswerHoldsBackNothing(t *testing.T) {
	inTempDir(t)
	got, gaveUp := make(chan string, 100), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- string(body)
		if strings.Contains(string(body), "slow") {
			<-r.Context().Done()
			close(gaveUp)
		}
	}))
	defer srv.Close()

	send := startPoster(t, srv.URL, "max-retries: 1, retries-interval: 60000")
	require.Equal(t, send("message/private/friend", "user_id", 10001, "slow", true), receive(t, got))
	require.Equal(t, send("message/private/friend", "user_id", 10001), receive(t, got), "before the answer")
	<-gaveUp
	require.Equal(t, send("message/private/friend", "user_id", 10001), receive(t, got), "after the client's timeout")
}

func TestHTTPPostRepeatsDoNotHoldBackTheQueue(t *testing.T) {
	inTempDir(t)
	var up atomic.Bool
	refused, got, answer := make(chan string, 100), make(chan string, 100), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case !up.Load():
			refused <- string(body)
			panic(http.ErrAbortHandler) // drops the connection without an answer
		case strings.Contains(string(body), "slow"):
			select {
			case <-r.Context().Done():
			case <-answer:
			}
		default:
			got <- string(body)
		}
	}))
	defer srv.Close()

	send := startPoster(t, srv.URL, "max-retries: 1000, retries-interval: 100")
	send("message/private/friend", "user_id", 10001, "slow", 1)
	receive(t, refused)
	time.Sleep(50 * time.Millisecond) // for the client to notice
	send("message/private/friend", "user_id", 10001, "slow", 2)
	third := send("message/private/friend", "user_id", 10001, "n", 3)
	up.Store(true)
	fourth := send("message/private/friend", "user_id", 10001, "n", 4)

	// Each slow one is given up once, after 5 s, and repeated from then on.
	require.Eventually(t, func() bool { return len(got) == 2 }, 20*time.Second, 10*time.Millisecond)
	require.Equal(t, third, receive(t, got))
	require.Equal(t, fourth, receive(t, got))
	close(answer)
	require.Eventually(t, func() bool { return len(eventFiles(t)) == 0 }, 5*time.Second, time.Millisecond)
}
