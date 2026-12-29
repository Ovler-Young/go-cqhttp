package gocq

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"strings"
	"time"

	"github.com/Ovler-Young/MiraiGo/binary"
	"github.com/Ovler-Young/MiraiGo/client"
	"github.com/Ovler-Young/MiraiGo/utils"
	"github.com/mattn/go-colorable"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"gopkg.ilharper.com/x/isatty"
	"rsc.io/qr"

	"github.com/Ovler-Young/go-cqhttp/global"
	"github.com/Ovler-Young/go-cqhttp/internal/base"
	"github.com/Ovler-Young/go-cqhttp/internal/download"
)

var console = bufio.NewReader(os.Stdin)

func readLine() (str string) {
	str, _ = console.ReadString('\n')
	str = strings.TrimSpace(str)
	return
}

func readLineTimeout(t time.Duration) {
	r := make(chan string)
	go func() {
		select {
		case r <- readLine():
		case <-time.After(t):
		}
	}()
	select {
	case <-r:
	case <-time.After(t):
	}
}

func readIfTTY(de string) (str string) {
	if isatty.Isatty(os.Stdin.Fd()) {
		return readLine()
	}
	log.Warnf("未检测到输入终端，自动选择%s.", de)
	return de
}

var cli *client.QQClient
var device *client.DeviceInfo

// ErrSMSRequestError SMS请求出错
var ErrSMSRequestError = errors.New("sms request error")

func commonLogin() error {
	res, err := cli.Login()
	if err != nil {
		return err
	}
	return loginResponseProcessor(res)
}

func printQRCode(imgData []byte) {
	const (
		black = "\033[48;5;0m  \033[0m"
		white = "\033[48;5;7m  \033[0m"
	)
	img, err := png.Decode(bytes.NewReader(imgData))
	if err != nil {
		log.Panic(err)
	}
	data := img.(*image.Gray).Pix
	bound := img.Bounds().Max.X
	buf := make([]byte, 0, (bound*4+1)*(bound))
	i := 0
	for y := 0; y < bound; y++ {
		i = y * bound
		for x := 0; x < bound; x++ {
			if data[i] != 255 {
				buf = append(buf, white...)
			} else {
				buf = append(buf, black...)
			}
			i++
		}
		buf = append(buf, '\n')
	}
	_, _ = colorable.NewColorableStdout().Write(buf)
}

// qrcodeRetryDelay is the pause between a code that failed and the next one.
const qrcodeRetryDelay = 5 * time.Second

// While a login by code is under way, loginFile holds what the user has to be shown, and the QQ plugin of EFB sends it
// to them. What they type comes back in loginAnswerFile.
const (
	loginFile       = "login.json"
	loginAnswerFile = "login_answer.txt"
)

// loginPrompt is one message to the user. It stays the same message, with another picture, as long as its ID does.
type loginPrompt struct {
	ID      int64  `json:"id"`
	Text    string `json:"text"`
	Picture []byte `json:"picture"`
	Answer  bool   `json:"answer"` // whether QQ waits for something the user types
}

// loginClient is what a login by code needs of client.QQClient.
type loginClient interface {
	FetchQRCodeCustomSize(size, margin, ecLevel uint32) (*client.QRCodeLoginResponse, error)
	QueryQRCodeStatus(sig []byte) (*client.QRCodeLoginResponse, error)
	QRCodeLogin(info *client.QRCodeLoginInfo) (*client.LoginResponse, error)
	SubmitTicket(ticket string) (*client.LoginResponse, error)
	SubmitCaptcha(result string, sign []byte) (*client.LoginResponse, error)
	RequestSMS() bool
	SubmitSMS(code string) (*client.LoginResponse, error)
	GenToken() []byte
	Disconnect()
	Release()
}

// submit sends what the user has typed to QQ.
type submit func(text string) (*client.LoginResponse, error)

// newLoginClient makes a client that only gets the token of a login, so that it can run beside cli. Each code gets a
// new one: a client looks up the servers only once, and one that connects again can take that for a lost connection.
func newLoginClient() loginClient {
	c := newClient()
	c.TokenOnly = true
	own := *device // a login changes the key in it
	c.UseDevice(&own)
	return c
}

// codeLogin shows codes to scan until a login with one succeeds and returns its token, or nil when the login is not
// needed any more. If QQ wants more than the scan, that is shown too, together with the next code: the user can answer
// it, or settle it elsewhere and scan again.
func codeLogin(text string, open func() loginClient, needed func() bool, sleep func(time.Duration)) (token []byte) {
	var (
		check  *loginPrompt // what QQ has answered to the last login
		answer submit       // for the login that waits for the user, if one does
		asking loginClient  // the client of that login
	)
	closeClient := func(c loginClient) {
		if c != nil {
			c.Disconnect()
			c.Release()
		}
	}
	defer func() { closeClient(asking) }()
	// finish takes the answer to a login of c. Without a token it leaves in check what the user has to know.
	finish := func(c loginClient, res *client.LoginResponse, err error) []byte {
		if asking != c {
			closeClient(asking)
		}
		asking = c // closed at the end, or when it waits for nothing any more
		if err == nil && res.Success {
			token := c.GenToken()
			uin := binary.NewReader(token).ReadInt64()
			if base.Account.Uin == 0 || uin == base.Account.Uin {
				return token
			}
			err = errors.Errorf("扫码的账号是 %v，应为 %v", uin, base.Account.Uin)
		}
		check = &loginPrompt{ID: time.Now().UnixNano()}
		if err != nil {
			check.Text, answer = fmt.Sprintf("QQ 登录失败：%v。请重新扫登录码。", err), nil
		} else {
			check.Text, check.Picture, answer = explain(c, res)
		}
		if check.Answer = answer != nil; !check.Answer {
			closeClient(c)
			asking = nil
		}
		log.Warn(check.Text)
		_ = os.Remove(loginAnswerFile) // it was for an earlier question
		return nil
	}

	id := time.Now().UnixNano()
	for ; needed(); sleep(qrcodeRetryDelay) {
		c := open()
		rsp, err := c.FetchQRCodeCustomSize(1, 2, 1)
		if err != nil {
			log.Warnf("获取二维码失败: %v", err)
			closeClient(c)
			continue
		}
		code := &loginPrompt{ID: id, Text: text, Picture: rsp.ImageData}
		showLogin(check, code)
		log.Infof("%s (qrcode.png)", text)
		printQRCode(rsp.ImageData)
		prevState := rsp.State
	poll:
		for {
			sleep(time.Second)
			if typed := loginAnswer(); typed != "" && answer != nil {
				res, err := answer(typed)
				if token = finish(asking, res, err); token != nil {
					closeClient(c)
					return token
				}
				showLogin(check, code)
			}
			s, err := c.QueryQRCodeStatus(rsp.Sig)
			if err != nil {
				log.Warnf("查询二维码状态失败: %v", err)
				break
			}
			if prevState == s.State {
				continue
			}
			prevState = s.State
			switch s.State {
			case client.QRCodeCanceled:
				log.Warnf("扫码被用户取消.")
				break poll
			case client.QRCodeTimeout:
				log.Warnf("二维码过期")
				break poll
			case client.QRCodeWaitingForConfirm:
				log.Infof("扫码成功, 请在手机端确认登录.")
			case client.QRCodeConfirmed:
				showLogin()
				res, err := c.QRCodeLogin(s.LoginInfo)
				if token = finish(c, res, err); token != nil {
					return token
				}
				id = time.Now().UnixNano() // the next code comes after check, as a message of its own
				break poll
			case client.QRCodeImageFetch, client.QRCodeWaitingForScan:
				// ignore
			}
		}
		if c != asking {
			closeClient(c)
		}
		showLogin(check)
	}
	return nil
}

// explain tells the user what QQ wants before it accepts the login, and how to send that to QQ if it is to be typed.
func explain(c loginClient, res *client.LoginResponse) (text string, picture []byte, answer submit) {
	const verify = "用手机打开这个链接，或用手机 QQ 扫图中的码，完成验证后再扫登录码。\n"
	switch res.Error {
	case client.SliderNeededError:
		return "QQ 要求滑块验证。请在电脑浏览器中按 F12 打开“网络”页，再打开这个链接完成滑块，然后把 cap_union_new_verify " +
			"返回内容中的 ticket 回复到这里；也可以直接重新扫登录码。\n" + res.VerifyUrl, linkCode(res.VerifyUrl), c.SubmitTicket
	case client.NeedCaptcha:
		return "QQ 要求输入验证码。请回复图中的字符。", res.CaptchaImage, func(text string) (*client.LoginResponse, error) {
			return c.SubmitCaptcha(text, res.CaptchaSign)
		}
	case client.UnsafeDeviceError:
		return "QQ 要求验证这台设备。请" + verify + res.VerifyUrl, linkCode(res.VerifyUrl), nil
	case client.SMSNeededError, client.SMSOrVerifyNeededError:
		if c.RequestSMS() {
			text, answer = fmt.Sprintf("QQ 要求验证这台设备，已向手机 %v 发送短信。请回复短信验证码。", res.SMSPhone), c.SubmitSMS
		} else {
			text = fmt.Sprintf("QQ 要求验证这台设备，但没能向手机 %v 发送短信，可能是请求太频繁。请过一会儿再扫登录码。", res.SMSPhone)
		}
		if res.VerifyUrl != "" {
			return text + "\n也可以" + verify + res.VerifyUrl, linkCode(res.VerifyUrl), answer
		}
		return text, nil, answer
	}
	text = fmt.Sprintf("QQ 拒绝了登录：%v（代码 %v）。", res.ErrorMessage, res.Code)
	switch res.Code {
	case 235:
		text += "这台设备的信息被封禁，需要删除 device.json。"
	case 237:
		text += "登录过于频繁，请先在手机 QQ 上按提示完成认证，过一段时间再试。"
	case 45:
		text += "账号被限制登录，可能需要配置签名服务器。"
	}
	return text + "请重新扫登录码。", nil, nil
}

// linkCode is the link as a code to scan, with one pixel per module like the codes of QQ.
func linkCode(link string) []byte {
	code, err := qr.Encode(link, qr.L)
	if err != nil {
		return nil // the link itself is in the text
	}
	const margin = 4
	img := image.NewGray(image.Rect(0, 0, code.Size+2*margin, code.Size+2*margin))
	for i := range img.Pix {
		if !code.Black(i%img.Stride-margin, i/img.Stride-margin) {
			img.Pix[i] = 255
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// showLogin hands the prompts to the QQ plugin, leaving out nil ones, and saves the picture of the last as qrcode.png.
func showLogin(prompts ...*loginPrompt) {
	list := make([]*loginPrompt, 0, len(prompts))
	for _, p := range prompts {
		if p != nil {
			list = append(list, p)
		}
	}
	data, err := json.Marshal(list)
	if err == nil {
		err = replaceFile(loginFile, data)
	}
	if err != nil {
		log.Errorf("保存 %s 时出现错误: %v", loginFile, err)
	}
	_ = os.Remove("qrcode.png")
	if len(list) > 0 && len(list[len(list)-1].Picture) > 0 {
		_ = os.WriteFile("qrcode.png", list[len(list)-1].Picture, 0o644)
	}
}

// loginAnswer takes what the user has typed, empty if there is nothing.
func loginAnswer() string {
	data, err := os.ReadFile(loginAnswerFile)
	if err != nil {
		return ""
	}
	_ = os.Remove(loginAnswerFile)
	return strings.TrimSpace(string(data))
}

// endLogin tells the QQ plugin that no login by code is under way any more.
func endLogin() {
	for _, file := range []string{loginFile, loginAnswerFile, "qrcode.png"} {
		_ = os.Remove(file)
	}
}

// replaceFile writes a file that others read or that must survive a crash.
func replaceFile(file string, data []byte) error {
	err := os.WriteFile(file+".tmp", data, 0o600)
	if err == nil {
		err = os.Rename(file+".tmp", file)
	}
	if err != nil {
		_ = os.Remove(file + ".tmp")
	}
	return err
}

func loginResponseProcessor(res *client.LoginResponse) error {
	var err error
	for {
		if err != nil {
			return err
		}
		if res.Success {
			return nil
		}
		var text string
		switch res.Error {
		case client.SliderNeededError:
			log.Warnf("登录需要滑条验证码, 请验证后重试.")
			ticket := getTicket(res.VerifyUrl)
			if ticket == "" {
				log.Infof("按 Enter 继续....")
				readLine()
				os.Exit(0)
			}
			res, err = cli.SubmitTicket(ticket)
			continue
		case client.NeedCaptcha:
			log.Warnf("登录需要验证码.")
			_ = os.WriteFile("captcha.jpg", res.CaptchaImage, 0o644)
			log.Warnf("请输入验证码 (captcha.jpg)： (Enter 提交)")
			text = readLine()
			global.DelFile("captcha.jpg")
			res, err = cli.SubmitCaptcha(text, res.CaptchaSign)
			continue
		case client.SMSNeededError:
			log.Warnf("账号已开启设备锁, 按 Enter 向手机 %v 发送短信验证码.", res.SMSPhone)
			readLine()
			if !cli.RequestSMS() {
				log.Warnf("发送验证码失败，可能是请求过于频繁.")
				return errors.WithStack(ErrSMSRequestError)
			}
			log.Warn("请输入短信验证码： (Enter 提交)")
			text = readLine()
			res, err = cli.SubmitSMS(text)
			continue
		case client.SMSOrVerifyNeededError:
			log.Warnf("账号已开启设备锁，请选择验证方式:")
			log.Warnf("1. 向手机 %v 发送短信验证码", res.SMSPhone)
			log.Warnf("2. 使用手机QQ扫码验证.")
			log.Warn("请输入(1 - 2)：")
			text = readIfTTY("2")
			if strings.Contains(text, "1") {
				if !cli.RequestSMS() {
					log.Warnf("发送验证码失败，可能是请求过于频繁.")
					return errors.WithStack(ErrSMSRequestError)
				}
				log.Warn("请输入短信验证码： (Enter 提交)")
				text = readLine()
				res, err = cli.SubmitSMS(text)
				continue
			}
			fallthrough
		case client.UnsafeDeviceError:
			log.Warnf("账号已开启设备锁，请前往 -> %v <- 验证后重启Bot.", res.VerifyUrl)
			log.Infof("按 Enter 或等待 5s 后继续....")
			readLineTimeout(time.Second * 5)
			os.Exit(0)
		case client.OtherLoginError, client.UnknownLoginError, client.TooManySMSRequestError:
			msg := res.ErrorMessage
			log.Warnf("登录失败: %v Code: %v", msg, res.Code)
			switch res.Code {
			case 235:
				log.Warnf("设备信息被封禁, 请删除 device.json 后重试.")
			case 237:
				log.Warnf("登录过于频繁, 请在手机QQ登录并根据提示完成认证后等一段时间重试")
			case 45:
				log.Warnf("你的账号被限制登录, 请配置 SignServer 后重试")
			}
			log.Infof("按 Enter 继续....")
			readLine()
			os.Exit(0)
		}
	}
}

func getTicket(u string) string {
	log.Warnf("请选择提交滑块ticket方式:")
	log.Warnf("1. 自动提交")
	log.Warnf("2. 手动抓取提交")
	log.Warn("请输入(1 - 2)：")
	text := readLine()
	id := utils.RandomString(8)
	auto := !strings.Contains(text, "2")
	if auto {
		u = strings.ReplaceAll(u, "https://ssl.captcha.qq.com/template/wireless_mqq_captcha.html?", fmt.Sprintf("https://captcha.go-cqhttp.org/captcha?id=%v&", id))
	}
	log.Warnf("请前往该地址验证 -> %v ", u)
	if !auto {
		log.Warn("请输入ticket： (Enter 提交)")
		return readLine()
	}

	for count := 120; count > 0; count-- {
		str := fetchCaptcha(id)
		if str != "" {
			return str
		}
		time.Sleep(time.Second)
	}
	log.Warnf("验证超时")
	return ""
}

func fetchCaptcha(id string) string {
	g, err := download.Request{URL: "https://captcha.go-cqhttp.org/captcha/ticket?id=" + id}.JSON()
	if err != nil {
		log.Debugf("获取 Ticket 时出现错误: %v", err)
		return ""
	}
	if g.Get("ticket").Exists() {
		return g.Get("ticket").String()
	}
	return ""
}
