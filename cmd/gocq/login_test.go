package gocq

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"testing"
	"time"

	"github.com/Ovler-Young/MiraiGo/binary"
	"github.com/Ovler-Young/MiraiGo/client"
	"github.com/stretchr/testify/require"

	"github.com/Ovler-Young/go-cqhttp/internal/base"
	"github.com/Ovler-Young/go-cqhttp/modules/config"
)

var errTimedOut = errors.New("Packet timed out")

const noAnswer client.QRCodeLoginState = -1

// qqLogin plays QQ and the user for codeLogin.
type qqLogin struct {
	t *testing.T
	// The answers to the queries for each code, nil if it cannot be fetched. The last one repeats.
	codes [][]client.QRCodeLoginState
	// The answers to the logins, whether by a scan or by something typed. The last one is a success.
	logins []*client.LoginResponse
	typed  []string // by the user, one for each question
	noSMS  bool
	others int // how many scans are with another account

	clients   []*standInClient
	submitted []string
	sms       int
	shown     []loginPrompt // each message to the user once, in order
	pictures  int           // how often a picture took the place of another in the same message
}

type standInClient struct {
	*qqLogin
	number int // from 1 on, which is also the width of its code
	closed bool
}

func (q *qqLogin) open() loginClient {
	if n := len(q.clients); n > 0 {
		require.True(q.t, q.clients[n-1].closed || q.waits(), "a client is left open")
	}
	q.clients = append(q.clients, &standInClient{qqLogin: q, number: len(q.clients) + 1})
	return q.clients[len(q.clients)-1]
}

func (q *qqLogin) prompts() (list []loginPrompt) {
	data, err := os.ReadFile(loginFile)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(q.t, err)
	require.NoError(q.t, json.Unmarshal(data, &list))
	return list
}

func (q *qqLogin) waits() bool {
	list := q.prompts()
	return len(list) > 0 && list[0].Answer
}

// look does what the QQ plugin does every few seconds, and types what the user has to say.
func (q *qqLogin) look(time.Duration) {
next:
	for _, p := range q.prompts() {
		for i, old := range q.shown {
			if old.ID == p.ID {
				require.Equal(q.t, old.Text, p.Text)
				if !bytes.Equal(old.Picture, p.Picture) {
					q.shown[i] = p
					q.pictures++
				}
				continue next
			}
		}
		q.shown = append(q.shown, p)
		if p.Answer && len(q.typed) > 0 {
			require.NoError(q.t, os.WriteFile(loginAnswerFile, []byte(q.typed[0]+"\n"), 0o600))
			q.typed = q.typed[1:]
		}
	}
}

func (c *standInClient) FetchQRCodeCustomSize(_, _, _ uint32) (*client.QRCodeLoginResponse, error) {
	if c.codes[0] == nil {
		c.codes = c.codes[1:]
		return nil, errTimedOut
	}
	var img bytes.Buffer
	require.NoError(c.t, png.Encode(&img, image.NewGray(image.Rect(0, 0, c.number, c.number))))
	return &client.QRCodeLoginResponse{State: client.QRCodeImageFetch, ImageData: img.Bytes(), Sig: []byte{byte(c.number)}}, nil
}

func (c *standInClient) QueryQRCodeStatus(sig []byte) (*client.QRCodeLoginResponse, error) {
	require.False(c.t, c.closed)
	require.Equal(c.t, []byte{byte(c.number)}, sig)
	list := c.prompts()
	shown, err := png.DecodeConfig(bytes.NewReader(list[len(list)-1].Picture))
	require.NoError(c.t, err)
	require.Equal(c.t, c.number, shown.Width, "the code shown is not the one that is asked about")
	file, err := os.ReadFile("qrcode.png")
	require.NoError(c.t, err)
	require.Equal(c.t, list[len(list)-1].Picture, file)

	require.NotEmpty(c.t, c.codes[0], "asked again about a dead code")
	state := c.codes[0][0]
	if c.codes[0] = c.codes[0][1:]; len(c.codes[0]) == 0 && len(c.codes) > 1 {
		c.codes = c.codes[1:]
	}
	if state == noAnswer {
		return nil, errTimedOut
	}
	return &client.QRCodeLoginResponse{State: state, LoginInfo: new(client.QRCodeLoginInfo)}, nil
}

func (c *standInClient) login(how string) (*client.LoginResponse, error) {
	require.False(c.t, c.closed, "the login that waited is closed")
	c.submitted = append(c.submitted, how)
	res := c.logins[0]
	c.logins = c.logins[1:]
	if res == nil {
		return nil, errTimedOut
	}
	return res, nil
}

func (c *standInClient) QRCodeLogin(*client.QRCodeLoginInfo) (*client.LoginResponse, error) {
	require.Empty(c.t, c.prompts(), "a used code is still shown")
	return c.login("scan")
}

func (c *standInClient) SubmitTicket(ticket string) (*client.LoginResponse, error) {
	return c.login("ticket " + ticket)
}

func (c *standInClient) SubmitCaptcha(result string, sign []byte) (*client.LoginResponse, error) {
	return c.login("captcha " + result + " " + string(sign))
}

func (c *standInClient) SubmitSMS(code string) (*client.LoginResponse, error) {
	return c.login("sms " + code)
}

func (c *standInClient) RequestSMS() bool {
	c.sms++
	return !c.noSMS
}

func (c *standInClient) GenToken() []byte {
	uin := uint64(10000)
	if c.others > 0 {
		c.others--
		uin++
	}
	return binary.NewWriterF(func(w *binary.Writer) { w.WriteUInt64(uin) })
}

func (c *standInClient) Disconnect() { c.closed = true }
func (c *standInClient) Release()    {}

func inTempDir(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(t.TempDir()))
	t.Cleanup(func() { require.NoError(t, os.Chdir(wd)) })
}

func (q *qqLogin) run(t *testing.T) {
	inTempDir(t)
	account := base.Account
	base.Account = &config.Account{Uin: 10000}
	defer func() { base.Account = account }()
	q.t = t
	token := codeLogin("scan", q.open, func() bool { return true }, q.look)
	require.Equal(t, int64(10000), binary.NewReader(token).ReadInt64())
	require.Empty(t, q.logins)
	for _, c := range q.clients {
		require.True(t, c.closed, "client %d is left open", c.number)
	}
	endLogin()
	left, err := os.ReadDir(".")
	require.NoError(t, err)
	require.Empty(t, left)
}

var (
	waiting = []client.QRCodeLoginState{client.QRCodeWaitingForScan, client.QRCodeWaitingForScan, client.QRCodeWaitingForScan, client.QRCodeTimeout}
	scanned = []client.QRCodeLoginState{client.QRCodeWaitingForScan, client.QRCodeWaitingForConfirm, client.QRCodeConfirmed}
	success = &client.LoginResponse{Success: true}
)

func TestCodeIsRenewedInTheSameMessage(t *testing.T) {
	q := &qqLogin{logins: []*client.LoginResponse{success}, codes: [][]client.QRCodeLoginState{
		nil,
		waiting,
		{client.QRCodeWaitingForScan, client.QRCodeWaitingForConfirm, client.QRCodeCanceled},
		{client.QRCodeWaitingForScan, noAnswer},
		nil,
		{client.QRCodeTimeout},
		scanned,
	}}
	q.run(t)
	require.Len(t, q.clients, 7)
	require.Len(t, q.shown, 1)
	require.Equal(t, 4, q.pictures)
}

func TestQQWantsMoreThanTheScan(t *testing.T) {
	const link = "https://qq.example/verify?a=1&b=2"
	refused := &client.LoginResponse{Error: client.OtherLoginError, Code: 45, ErrorMessage: "禁止登录"}
	for name, c := range map[string]struct {
		answer    *client.LoginResponse
		noSMS     bool
		text      []string
		picture   bool
		sms       int
		submitted string // empty if there is nothing to type
	}{
		"slider":         {answer: &client.LoginResponse{Error: client.SliderNeededError, VerifyUrl: link}, text: []string{link, "ticket"}, picture: true, submitted: "ticket t1"},
		"captcha":        {answer: &client.LoginResponse{Error: client.NeedCaptcha, CaptchaImage: []byte("jpg"), CaptchaSign: []byte("sign")}, picture: true, submitted: "captcha t1 sign"},
		"sms":            {answer: &client.LoginResponse{Error: client.SMSNeededError, SMSPhone: "138****00"}, text: []string{"138****00"}, sms: 1, submitted: "sms t1"},
		"sms or link":    {answer: &client.LoginResponse{Error: client.SMSOrVerifyNeededError, SMSPhone: "138****00", VerifyUrl: link}, text: []string{"138****00", link}, picture: true, sms: 1, submitted: "sms t1"},
		"no sms or link": {answer: &client.LoginResponse{Error: client.SMSOrVerifyNeededError, SMSPhone: "138****00", VerifyUrl: link}, noSMS: true, text: []string{"没能", link}, picture: true, sms: 1},
		"link":           {answer: &client.LoginResponse{Error: client.UnsafeDeviceError, VerifyUrl: link}, text: []string{link}, picture: true},
		"refusal":        {answer: refused, text: []string{"禁止登录", "45"}},
		"many sms":       {answer: &client.LoginResponse{Error: client.TooManySMSRequestError, Code: 162}, text: []string{"162"}},
		"unknown":        {answer: &client.LoginResponse{Error: client.UnknownLoginError, Code: 2}, text: []string{"2"}},
		"no answer":      {answer: nil, text: []string{"timed out"}},
	} {
		check := func(t *testing.T, q *qqLogin) {
			require.Equal(t, "scan", q.shown[0].Text)
			for _, text := range c.text {
				require.Contains(t, q.shown[1].Text, text)
			}
			require.Equal(t, c.picture, len(q.shown[1].Picture) > 0)
			require.Equal(t, c.submitted != "", q.shown[1].Answer)
			require.Equal(t, "scan", q.shown[2].Text)
			require.Equal(t, c.sms, q.sms)
		}
		t.Run(name+"/scanned again", func(t *testing.T) {
			q := &qqLogin{logins: []*client.LoginResponse{c.answer, success}, noSMS: c.noSMS, codes: [][]client.QRCodeLoginState{scanned, waiting, scanned}}
			q.run(t)
			check(t, q)
			require.Equal(t, []string{"scan", "scan"}, q.submitted)
			require.Len(t, q.shown, 3)
		})
		if c.submitted == "" {
			continue
		}
		t.Run(name+"/typed", func(t *testing.T) {
			q := &qqLogin{logins: []*client.LoginResponse{c.answer, success}, typed: []string{"t1"}, codes: [][]client.QRCodeLoginState{scanned, waiting}}
			q.run(t)
			check(t, q)
			require.Equal(t, []string{"scan", c.submitted}, q.submitted)
			require.Len(t, q.shown, 3)
		})
		t.Run(name+"/typed wrong", func(t *testing.T) {
			q := &qqLogin{logins: []*client.LoginResponse{c.answer, refused, success}, typed: []string{"t1"}, codes: [][]client.QRCodeLoginState{scanned, waiting, scanned}}
			q.run(t)
			check(t, q)
			require.Equal(t, []string{"scan", c.submitted, "scan"}, q.submitted)
			require.Len(t, q.shown, 4)
			require.Contains(t, q.shown[3].Text, "禁止登录")
		})
	}
}

func TestScanWithAnotherAccount(t *testing.T) {
	q := &qqLogin{others: 1, logins: []*client.LoginResponse{success, success}, codes: [][]client.QRCodeLoginState{scanned, scanned}}
	q.run(t)
	require.Len(t, q.shown, 3)
	require.Contains(t, q.shown[1].Text, "10001")
}

func TestNoCodeForALoginThatIsNotNeeded(t *testing.T) {
	inTempDir(t)
	q := &qqLogin{t: t, codes: [][]client.QRCodeLoginState{waiting, waiting}}
	left := 2
	require.Nil(t, codeLogin("scan", q.open, func() bool { left--; return left >= 0 }, q.look))
	require.Len(t, q.clients, 2)
}
