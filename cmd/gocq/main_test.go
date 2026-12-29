package gocq

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Ovler-Young/MiraiGo/binary"
	"github.com/Ovler-Young/MiraiGo/binary/jce"
	"github.com/Ovler-Young/MiraiGo/client"
	"github.com/Ovler-Young/MiraiGo/utils"
	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"

	"github.com/Ovler-Young/go-cqhttp/internal/base"
)

func TestRemoveOldFiles(t *testing.T) {
	logs := test.NewGlobal()
	dir, target := t.TempDir(), filepath.Join(t.TempDir(), "target")
	old, young := filepath.Join(dir, "old"), filepath.Join(dir, "young")
	nested, link := filepath.Join(dir, "sub", "old"), filepath.Join(dir, "link")
	require.NoError(t, os.Mkdir(filepath.Dir(nested), 0o755))
	for file, age := range map[string]time.Duration{
		old:    cacheMaxAge + time.Minute,
		young:  cacheMaxAge - time.Minute,
		nested: 2 * cacheMaxAge,
		target: 2 * cacheMaxAge,
	} {
		require.NoError(t, os.WriteFile(file, nil, 0o644))
		mtime := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(file, mtime, mtime))
	}
	require.NoError(t, os.Symlink(target, link))

	removeOldFiles(dir, cacheMaxAge)
	require.NoFileExists(t, old)
	require.FileExists(t, young)

	// With no minimum age only the subfolder and the symlink are left.
	removeOldFiles(dir, 0)
	require.NoFileExists(t, young)
	require.FileExists(t, nested)
	require.FileExists(t, link)
	require.FileExists(t, target)

	removeOldFiles(filepath.Join(dir, "missing"), 0)
	require.Empty(t, logs.AllEntries())
}

// loggedIn makes cli a client that has just logged in with serveQQ. saved tells for each registration which login was
// saved before it.
func loggedIn(t *testing.T) (saved chan string) {
	inTempDir(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	web, qqWeb, resolver := http.DefaultTransport, utils.Client.Transport, net.DefaultResolver
	http.DefaultTransport, utils.Client.Transport = noNetwork{}, noNetwork{}
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no network")
	}}
	cli = newBotClient()
	t.Cleanup(func() {
		cli.Disconnect()
		cli, base.AccountToken = nil, nil
		http.DefaultTransport, utils.Client.Transport, net.DefaultResolver = web, qqWeb, resolver
		require.NoError(t, l.Close())
	})
	cli.UseDevice(client.GenRandomDevice())
	cli.SetCustomServer([]netip.AddrPort{netip.MustParseAddrPort(l.Addr().String())})

	d2 := func(token []byte) string {
		r := binary.NewReader(token)
		r.ReadInt64() // uin
		return string(r.ReadBytesShort())
	}
	saved = make(chan string, 1) // when the client registers
	go serveQQ(l, func() {
		file, _ := os.ReadFile("session.token")
		saved <- d2(file) + " in the file, " + d2(base.AccountToken) + " for a reconnect"
	})
	require.NoError(t, cli.TokenLogin(binary.NewWriterF(func(w *binary.Writer) {
		w.WriteUInt64(10000)
		for _, field := range [][]byte{[]byte("D2-0"), d2Key(0), []byte("TGT-0"), nil, nil, nil, ticketKey, nil, nil} {
			w.WriteBytesShort(field)
		}
	})))
	<-saved
	saveToken()
	return saved
}

func TestRenewedLoginIsSavedBeforeRegistering(t *testing.T) {
	saved := loggedIn(t)

	_, err := cli.RenewLogin()
	require.NoError(t, err)
	require.Equal(t, "D2-2 in the file, D2-2 for a reconnect", <-saved)

	file, err := os.ReadFile("session.token")
	require.NoError(t, err)
	require.Equal(t, base.AccountToken, file)
	require.NoError(t, os.Mkdir("session.token.tmp", 0o755)) // so that the next write fails
	logs := test.NewGlobal()
	_, err = cli.RenewLogin()
	require.NoError(t, err)
	require.Equal(t, "D2-2 in the file, D2-3 for a reconnect", <-saved)
	left, err := os.ReadFile("session.token")
	require.NoError(t, err)
	require.Equal(t, file, left)
	require.Equal(t, logrus.ErrorLevel, logs.LastEntry().Level)
}

// Zone does not take the login any more, not even with its keys renewed. The client goes on with the token of a new one.
func TestNewLoginAfterZoneHasRefused(t *testing.T) {
	saved := loggedIn(t)
	utils.Client.Transport = zone(func(cookie string) string {
		if strings.Contains(cookie, "p_skey=P-3;") {
			return `{"code":0}`
		}
		return `{"code":-3000}`
	})
	feed, err := cli.GetQzoneFeeds("")
	require.NoError(t, err)
	require.Contains(t, string(feed), "-3000")
	<-saved
	require.True(t, cli.ZoneRefused())
	require.True(t, cli.Online.Load(), "QQ goes on until the scan")

	require.NoError(t, switchLogin(cli.GenToken()))
	require.Equal(t, "D2-2 in the file, D2-2 for a reconnect", <-saved)
	require.True(t, cli.Online.Load())
	require.False(t, cli.ZoneRefused())
	file, err := os.ReadFile("session.token")
	require.NoError(t, err)
	require.Contains(t, string(file), "D2-3")
	feed, err = cli.GetQzoneFeeds("")
	require.NoError(t, err)
	require.Equal(t, `{"code":0}`, string(feed))
}

// The user scans while cli, whose connection is down, logs in again with the login from before.
func TestScanDuringAReconnect(t *testing.T) {
	for _, first := range []string{"old", "scanned"} { // the login that the reconnect uses
		t.Run(first, func(t *testing.T) {
			saved := loggedIn(t)
			old := cli.GenToken()
			scanned := bytes.Replace(old, []byte("D2-1"), []byte("D2-S"), 1)
			if first == "old" { // QQ gives the next key in that login
				scanned = bytes.Replace(scanned, d2Key(1), d2Key(2), 1)
			}
			requireSaved := func(d2 string) {
				t.Helper()
				file, err := os.ReadFile("session.token")
				require.NoError(t, err)
				require.Contains(t, string(file), d2)
				tokenLock.Lock()
				defer tokenLock.Unlock()
				require.Equal(t, file, base.AccountToken)
			}

			reLoginLock.Lock()
			cli.Disconnect()
			switched := make(chan error, 1)
			go func() { switched <- switchLogin(scanned) }()
			require.Eventually(t, func() bool {
				file, _ := os.ReadFile("session.token")
				return bytes.Equal(file, scanned)
			}, 5*time.Second, 10*time.Millisecond, "the scanned login is not saved while cli logs in again")

			if first == "old" { // it had read the token before the scan
				require.NoError(t, cli.TokenLogin(old))
				<-saved
				saveToken()
				requireSaved("D2-S")
			} else {
				require.NoError(t, tokenLogin())
				<-saved
				requireSaved("D2-2")
			}
			reLoginLock.Unlock()
			require.NoError(t, <-switched)
			require.True(t, cli.Online.Load())
			if first == "old" {
				require.Equal(t, "D2-S in the file, D2-S for a reconnect", <-saved)
				requireSaved("D2-3")
			} else {
				require.Empty(t, saved, "cli logs in once with the scanned login")
				requireSaved("D2-2")
			}
		})
	}
}

type zone func(cookie string) string

func (z zone) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(z(req.Header.Get("Cookie"))))}, nil
}

type noNetwork struct{}

func (noNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no network")
}

var ticketKey = []byte("KEY-OF-A-TICKET-")

// d2Key is the key of the login that consists of "TGT-<number>" and "D2-<number>".
func d2Key(number int) []byte { return []byte(fmt.Sprintf("KEY-%012d", number)) }

// serveQQ plays QQ for one client with login 0. Each key exchange gives the next login.
// A registration is answered after registering has returned.
func serveQQ(l net.Listener, registering func()) {
	login, session := 0, d2Key(0)
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		for r := binary.NewNetworkReader(conn); ; {
			size, err := r.ReadInt32()
			if err != nil {
				break
			}
			data, err := r.ReadBytes(int(size) - 4)
			if err != nil {
				break
			}
			packet, key, seq := binary.NewReader(data), session, int32(0)
			withLogin, encryption := packet.ReadInt32() == 10, packet.ReadByte()
			if withLogin {
				packet.ReadInt32Bytes() // D2
				key = d2Key(login)
			} else {
				seq = packet.ReadInt32()
			}
			if encryption == 2 {
				key = make([]byte, 16)
			}
			packet.ReadByte()
			packet.ReadString() // uin
			packet = binary.NewReader(binary.NewTeaCipher(key).Decrypt(packet.ReadAvailable()))
			packet.ReadInt32()
			if withLogin {
				seq = packet.ReadInt32()
				packet.ReadBytes(20)
				packet.ReadInt32Bytes() // TGT
			}
			command := packet.ReadString()
			answer := []byte("no") // the client goes on without what it has asked for
			switch command {
			case "wtlogin.exchange_emp":
				old := md5.Sum(d2Key(login))
				login++
				keys := binary.NewWriterF(func(w *binary.Writer) {
					w.WriteUInt16(0)
					w.WriteUInt16(0x10a)
					w.WriteStringShort(fmt.Sprintf("TGT-%d", login))
					w.WriteUInt16(0x143)
					w.WriteStringShort(fmt.Sprintf("D2-%d", login))
					w.WriteUInt16(0x305)
					w.WriteBytesShort(d2Key(login))
					w.WriteUInt16(0x512)
					w.WriteBytesShort(binary.NewWriterF(func(w *binary.Writer) {
						w.WriteUInt16(1)
						w.WriteStringShort("qzone.qq.com")
						w.WriteStringShort(fmt.Sprintf("P-%d", login))
						w.WriteStringShort("")
					}))
				})
				answer = binary.NewWriterF(func(w *binary.Writer) {
					w.Write([]byte{2, 13: 0, 14: 3, 15: 0})
					w.EncryptAndWrite(ticketKey, binary.NewWriterF(func(w *binary.Writer) {
						w.Write([]byte{0, 11, 0, 0, 0, 0x01, 0x19})
						w.WriteBytesShort(binary.NewTeaCipher(old[:]).Encrypt(keys))
					}))
					w.WriteByte(3)
				})
			case "StatSvc.register":
				registering()
				session = key
				answer = (&jce.RequestPacket{SBuffer: (&jce.RequestDataVersion2{Map: map[string]map[string][]byte{
					"SvcRespRegister": {"QQService.SvcRespRegister": {0x0A, 0xFC, 19, 0x0B}},
				}}).ToBytes()}).ToBytes()
			}
			head := binary.NewWriterF(func(w *binary.Writer) {
				w.WriteUInt32(uint32(seq))
				w.WriteUInt32(0)
				w.WriteString("")
				w.WriteString(command)
				w.WriteString("")
				w.WriteUInt32(0)
			})
			reply := binary.NewWriterF(func(w *binary.Writer) {
				w.WriteUInt32(11)
				w.WriteByte(encryption)
				w.WriteByte(0)
				w.WriteString("10000")
				w.EncryptAndWrite(key, binary.NewWriterF(func(w *binary.Writer) {
					w.WriteString(string(head))
					w.WriteString(string(answer))
				}))
			})
			_, _ = conn.Write(binary.NewWriterF(func(w *binary.Writer) { w.WriteString(string(reply)) }))
		}
	}
}
