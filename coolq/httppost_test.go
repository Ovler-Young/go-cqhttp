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

// startPoster starts a client that posts its events to url. The returned
// function dispatches an event and gives its JSON.
func startPoster(t *testing.T, url, retry string) func(typ string) string {
	var conf map[string]yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(fmt.Sprintf("http: {post: [{url: '%s', %s}]}", url, retry)), &conf))
	base.Servers = []map[string]yaml.Node{conf}
	bot := &coolq.CQBot{Client: &client.QQClient{Uin: 1}}
	servers.Run(bot)
	require.Eventually(t, func() bool { return bot.Reporters() == 1 }, 5*time.Second, time.Millisecond)

	sent, returned := make(chan string, 1), make(chan string, 1)
	bot.OnEventPush(func(e *coolq.Event) { sent <- strings.Clone(e.JSONString()) })
	return func(typ string) string {
		go func() {
			bot.DispatchEvent(typ, global.MSG{"raw_message": typ, "message_id": 1})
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
			wd, err := os.Getwd()
			require.NoError(t, err)
			require.NoError(t, os.Chdir(t.TempDir()))
			defer func() { _ = os.Chdir(wd) }()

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
