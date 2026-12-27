package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ovler-Young/MiraiGo/utils"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"gopkg.in/yaml.v3"

	"github.com/Ovler-Young/go-cqhttp/coolq"
	"github.com/Ovler-Young/go-cqhttp/global"
	"github.com/Ovler-Young/go-cqhttp/modules/api"
	"github.com/Ovler-Young/go-cqhttp/modules/config"
	"github.com/Ovler-Young/go-cqhttp/modules/filter"
	"github.com/Ovler-Young/go-cqhttp/pkg/onebot"
)

// HTTPServer HTTP通信相关配置
type HTTPServer struct {
	Disabled    bool   `yaml:"disabled"`
	Version     uint16 `yaml:"version"`
	Address     string `yaml:"address"`
	Host        string `yaml:"host"`
	Port        int    `yaml:"port"`
	Timeout     int32  `yaml:"timeout"`
	LongPolling struct {
		Enabled      bool `yaml:"enabled"`
		MaxQueueSize int  `yaml:"max-queue-size"`
	} `yaml:"long-polling"`
	Post []httpServerPost `yaml:"post"`

	MiddleWares `yaml:"middlewares"`
}

type httpServerPost struct {
	URL             string  `yaml:"url"`
	Secret          string  `yaml:"secret"`
	MaxRetries      *uint64 `yaml:"max-retries"`
	RetriesInterval *uint64 `yaml:"retries-interval"`
}

type httpServer struct {
	api         *api.Caller
	accessToken string
	spec        *onebot.Spec // onebot spec
}

// HTTPClient 反向HTTP上报客户端
type HTTPClient struct {
	bot             *coolq.CQBot
	secret          string
	addr            string
	filter          string
	apiPort         int
	timeout         int32
	client          *http.Client
	eventDir        string // events not answered yet, one file each
	MaxRetries      uint64
	RetriesInterval uint64

	lock    sync.Mutex
	waiting map[int64]*privateQueue // private chats with events that wait for the server
}

// event is an event on its way to the server.
type event struct {
	chat    int64 // the private chat it belongs to, 0 for all other events
	body    []byte
	file    string // kept until the event is answered, "" for heartbeats
	retries uint64
}

// privateQueue holds the events of a private chat that wait for the server.
type privateQueue struct {
	events []*event      // oldest first
	wake   chan struct{} // ends the wait for the next retry
}

type httpCtx struct {
	json     gjson.Result
	query    url.Values
	postForm url.Values
}

const httpDefault = `
  - http: # HTTP 通信设置
      address: 0.0.0.0:5700 # HTTP监听地址
      version: 11     # OneBot协议版本, 支持 11/12
      timeout: 5      # 反向 HTTP 超时时间, 单位秒，<5 时将被忽略
      long-polling:   # 长轮询拓展
        enabled: false       # 是否开启
        max-queue-size: 2000 # 消息队列大小，0 表示不限制队列大小，谨慎使用
      middlewares:
        <<: *default # 引用默认中间件
      post:           # 反向HTTP POST地址列表
      #- url: ''                # 地址
      #  secret: ''             # 密钥
      #  max-retries: 3         # 最大重试，0 时禁用
      #  retries-interval: 1500 # 重试时间，单位毫秒，0 时立即
      #- url: http://127.0.0.1:5701/ # 地址
      #  secret: ''                  # 密钥
      #  max-retries: 10             # 最大重试，0 时禁用
      #  retries-interval: 1000      # 重试时间，单位毫秒，0 时立即
`

func init() {
	config.AddServer(&config.Server{Brief: "HTTP通信", Default: httpDefault})
}

var joinQuery = regexp.MustCompile(`\[(.+?),(.+?)]\.0`)

func mayJSONParam(p string) bool {
	if strings.HasPrefix(p, "{") || strings.HasPrefix(p, "[") {
		return gjson.Valid(p)
	}
	return false
}

func (h *httpCtx) get(pattern string, join bool) gjson.Result {
	// support gjson advanced syntax:
	// h.Get("[a,b].0") see usage in http_test.go. See issue #1241, #1325.
	if join && strings.HasPrefix(pattern, "[") && joinQuery.MatchString(pattern) {
		matched := joinQuery.FindStringSubmatch(pattern)
		if r := h.get(matched[1], false); r.Exists() {
			return r
		}
		return h.get(matched[2], false)
	}

	if h.postForm != nil {
		if form := h.postForm.Get(pattern); form != "" {
			if mayJSONParam(form) {
				return gjson.Result{Type: gjson.JSON, Raw: form}
			}
			return gjson.Result{Type: gjson.String, Str: form}
		}
	}
	if h.query != nil {
		if query := h.query.Get(pattern); query != "" {
			if mayJSONParam(query) {
				return gjson.Result{Type: gjson.JSON, Raw: query}
			}
			return gjson.Result{Type: gjson.String, Str: query}
		}
	}
	return gjson.Result{}
}

func (h *httpCtx) Get(s string) gjson.Result {
	j := h.json.Get(s)
	if j.Exists() {
		return j
	}
	return h.get(s, true)
}

func (s *httpServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	var ctx httpCtx
	contentType := request.Header.Get("Content-Type")
	switch request.Method {
	case http.MethodPost:
		// todo: msg pack
		if s.spec.Version == 12 && strings.Contains(contentType, "application/msgpack") {
			log.Warnf("请求 %v 数据类型暂不支持: MsgPack", request.RequestURI)
			writer.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}

		if strings.Contains(contentType, "application/json") {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				log.Warnf("获取请求 %v 的Body时出现错误: %v", request.RequestURI, err)
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			if !gjson.ValidBytes(body) {
				log.Warnf("已拒绝客户端 %v 的请求: 非法Json", request.RemoteAddr)
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			ctx.json = gjson.Parse(utils.B2S(body))
		}
		if strings.Contains(contentType, "application/x-www-form-urlencoded") {
			err := request.ParseForm()
			if err != nil {
				log.Warnf("已拒绝客户端 %v 的请求: %v", request.RemoteAddr, err)
				writer.WriteHeader(http.StatusBadRequest)
			}
			ctx.postForm = request.PostForm
		}
		fallthrough
	case http.MethodGet:
		ctx.query = request.URL.Query()

	default:
		log.Warnf("已拒绝客户端 %v 的请求: 方法错误", request.RemoteAddr)
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	if status := checkAuth(request, s.accessToken); status != http.StatusOK {
		writer.WriteHeader(status)
		return
	}

	var response global.MSG
	if request.URL.Path == "/" {
		action := strings.TrimSuffix(ctx.Get("action").Str, "_async")
		log.Debugf("HTTPServer接收到API调用: %v", action)
		response = s.api.Call(action, s.spec, ctx.Get("params"))
	} else {
		action := strings.TrimPrefix(request.URL.Path, "/")
		action = strings.TrimSuffix(action, "_async")
		log.Debugf("HTTPServer接收到API调用: %v", action)
		response = s.api.Call(action, s.spec, &ctx)
	}

	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(writer).Encode(response)
}

func checkAuth(req *http.Request, token string) int {
	if token == "" { // quick path
		return http.StatusOK
	}

	auth := req.Header.Get("Authorization")
	if auth == "" {
		auth = req.URL.Query().Get("access_token")
	} else {
		_, after, ok := strings.Cut(auth, " ")
		if ok {
			auth = after
		}
	}

	switch auth {
	case token:
		return http.StatusOK
	case "":
		return http.StatusUnauthorized
	default:
		return http.StatusForbidden
	}
}

func puint64Operator(p *uint64, def uint64) uint64 {
	if p == nil {
		return def
	}
	return *p
}

// runHTTP 启动HTTP服务器与HTTP上报客户端
func runHTTP(bot *coolq.CQBot, node yaml.Node) {
	var conf HTTPServer
	switch err := node.Decode(&conf); {
	case err != nil:
		log.Warn("读取http配置失败 :", err)
		fallthrough
	case conf.Disabled:
		return
	}
	network, addr := "tcp", conf.Address
	s := &httpServer{accessToken: conf.AccessToken}
	switch conf.Version {
	default:
		// default v11
		s.spec = onebot.V11
	case 12:
		s.spec = onebot.V12
	}
	switch {
	case conf.Address != "":
		uri, err := url.Parse(conf.Address)
		if err == nil && uri.Scheme != "" {
			network = uri.Scheme
			addr = uri.Host + uri.Path
		}
	case conf.Host != "" || conf.Port != 0:
		addr = fmt.Sprintf("%s:%d", conf.Host, conf.Port)
		log.Warnln("HTTP 服务器使用了过时的配置格式，请更新配置文件！")
	default:
		goto client
	}
	s.api = api.NewCaller(bot)
	if conf.RateLimit.Enabled {
		s.api.Use(rateLimit(conf.RateLimit.Frequency, conf.RateLimit.Bucket))
	}
	if conf.LongPolling.Enabled {
		s.api.Use(longPolling(bot, conf.LongPolling.MaxQueueSize))
	}
	go func() {
		listener, err := net.Listen(network, addr)
		if err != nil {
			log.Infof("HTTP 服务启动失败, 请检查端口是否被占用: %v", err)
			log.Warnf("将在五秒后退出.")
			time.Sleep(time.Second * 5)
			os.Exit(1)
		}
		log.Infof("CQ HTTP 服务器已启动: %v", listener.Addr())
		log.Fatal(http.Serve(listener, s))
	}()
client:
	for _, c := range conf.Post {
		if c.URL != "" {
			go (&HTTPClient{
				bot:             bot,
				secret:          c.Secret,
				addr:            c.URL,
				apiPort:         conf.Port,
				filter:          conf.Filter,
				timeout:         conf.Timeout,
				MaxRetries:      puint64Operator(c.MaxRetries, 3),
				RetriesInterval: puint64Operator(c.RetriesInterval, 1500),
			}).Run()
		}
	}
}

// Run 运行反向HTTP服务
func (c *HTTPClient) Run() {
	filter.Add(c.filter)
	if c.timeout < 5 {
		c.timeout = 5
	}
	rawAddress := c.addr
	network, address := resolveURI(c.addr)
	client := &http.Client{
		Timeout: time.Second * time.Duration(c.timeout),
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
				if network == "unix" {
					host, _, err := net.SplitHostPort(addr)
					if err != nil {
						host = addr
					}
					filepath, err := base64.RawURLEncoding.DecodeString(host)
					if err == nil {
						addr = string(filepath)
					}
				}
				return net.Dial(network, addr)
			},
		},
	}
	c.addr = address // clean path
	c.client = client
	c.waiting = make(map[int64]*privateQueue)
	// Every post address gets every event, so each one has its own files.
	sum := sha1.Sum([]byte(rawAddress))
	c.eventDir = path.Join("data/events", hex.EncodeToString(sum[:8]))
	_ = os.MkdirAll(c.eventDir, 0o755)
	// Listed before new events can add files, oldest first.
	leftover, err := os.ReadDir(c.eventDir)
	if err != nil {
		log.Warnf("事件文件夹 %v 不可用, 重启后将不会补发未送达的事件: %v", c.eventDir, err)
	}
	log.Infof("HTTP POST上报器已启动: %v, 上次运行未送达的事件: %d 个", rawAddress, len(leftover))
	var others []*event
	c.lock.Lock() // new private events come after the ones from the last run
	c.bot.OnEventPush(c.onBotPushEvent)
	for _, entry := range leftover {
		file := path.Join(c.eventDir, entry.Name())
		body, err := os.ReadFile(file)
		if err != nil || !gjson.ValidBytes(body) {
			log.Warnf("跳过无法读取的事件文件 %v: %q %v", file, body, err)
			continue
		}
		ev := &event{chat: privateChat(body), body: body, file: file}
		if ev.chat != 0 {
			c.hold(ev, true)
		} else {
			others = append(others, ev)
		}
	}
	c.lock.Unlock()
	for _, ev := range others {
		c.post(ev)
	}
}

func (c *HTTPClient) onBotPushEvent(e *coolq.Event) {
	if c.filter != "" {
		flt := filter.Find(c.filter)
		if flt != nil && !flt.Eval(gjson.Parse(e.JSONString())) {
			log.Debugf("上报Event %v 到 HTTP 服务器 %s 时被过滤.", c.addr, e.JSONBytes())
			return
		}
	}

	if e.Raw.PostType == "meta_event" {
		// Not worth keeping. Waiting here holds back the next heartbeat, so
		// they do not pile up while the server is away.
		c.post(&event{body: e.JSONBytes()})
		return
	}
	body := bytes.Clone(e.JSONBytes()) // the buffer is reused after return
	file := path.Join(c.eventDir, fmt.Sprintf("%d-%08x.json", time.Now().UnixNano(), rand.Uint32()))
	if err := os.WriteFile(file, body, 0o600); err != nil {
		log.Warnf("保存事件 %s 失败, 重启后将不会补发: %v", body, err)
	}
	ev := &event{chat: privateChat(body), body: body, file: file}
	if ev.chat != 0 {
		c.postPrivate(ev, e.Raw.CaughtUp)
	} else {
		go c.post(ev)
	}
}

// privateChat returns the other side of the private chat that an event belongs
// to, 0 if it belongs to none.
func privateChat(body []byte) int64 {
	f := gjson.GetManyBytes(body, "group_id", "guild_id", "user_id", "self_id", "target_id")
	switch user := f[2].Int(); {
	case f[0].Exists() || f[1].Exists():
		return 0
	case user == f[3].Int():
		return f[4].Int()
	default:
		return user
	}
}

// post posts an event until it is answered or the retries are used up.
func (c *HTTPClient) post(ev *event) {
	for c.try(ev) != nil {
		time.Sleep(c.interval())
		ev.retries++
	}
}

// postPrivate posts an event of a private chat. If older ones of the chat wait
// for the server, they are tried now and the event follows them. With inOrder
// the later ones of the chat also follow this one.
func (c *HTTPClient) postPrivate(ev *event, inOrder bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if inOrder || c.waiting[ev.chat] != nil {
		c.hold(ev, true)
		return
	}
	go c.tryPrivate(ev)
}

// hold puts an event in the queue of its chat; c.lock is held. With wake the
// queue is tried at once instead of after the retry interval.
func (c *HTTPClient) hold(ev *event, wake bool) {
	q := c.waiting[ev.chat]
	if q == nil {
		q = &privateQueue{wake: make(chan struct{}, 1)}
		c.waiting[ev.chat] = q
		go c.drain(ev.chat, q)
	}
	q.events = append(q.events, ev)
	sort.Slice(q.events, func(i, j int) bool { return q.events[i].file < q.events[j].file })
	if wake {
		select {
		case q.wake <- struct{}{}:
		default:
		}
	}
}

// drain posts the events of a queue one after another until none is left. The
// queue stays in c.waiting that long, so that new events of the chat join it.
func (c *HTTPClient) drain(chat int64, q *privateQueue) {
	for {
		select {
		case <-q.wake:
		case <-time.After(c.interval()):
			c.lock.Lock()
			for _, ev := range q.events {
				ev.retries++
			}
			c.lock.Unlock()
		}
		for {
			c.lock.Lock()
			if len(q.events) == 0 {
				delete(c.waiting, chat)
				c.lock.Unlock()
				return
			}
			ev := q.events[0]
			q.events = q.events[1:]
			c.lock.Unlock()
			if !c.tryPrivate(ev) {
				break
			}
		}
	}
}

// tryPrivate posts an event of a private chat once. It returns false if the
// server is away: the event is then in the queue of its chat.
func (c *HTTPClient) tryPrivate(ev *event) bool {
	err := c.try(ev)
	if err == nil {
		return true
	}
	if os.IsTimeout(err) {
		// The server has the event and is slow to answer, no other waits for it.
		// Its repeats skip the queue, whose events have not been tried yet.
		time.AfterFunc(c.interval(), func() {
			ev.retries++
			c.tryPrivate(ev)
		})
		return true
	}
	c.lock.Lock()
	defer c.lock.Unlock()
	c.hold(ev, false)
	return false
}

func (c *HTTPClient) interval() time.Duration {
	return time.Millisecond * time.Duration(c.RetriesInterval)
}

// try posts an event once and returns an error if it has to be tried again. Any
// answer, whatever its status, counts as delivered and removes the file.
func (c *HTTPClient) try(ev *event) error {
	defer func() {
		if pan := recover(); pan != nil {
			log.Warnf("处理事件 %s 时出现错误: %v \n%s", ev.body, pan, debug.Stack())
		}
	}()

	header := make(http.Header)
	header.Set("X-Self-ID", strconv.FormatInt(c.bot.Client.Uin, 10))
	header.Set("User-Agent", "CQHttp/4.15.0")
	header.Set("Content-Type", "application/json")
	if c.secret != "" {
		mac := hmac.New(sha1.New, []byte(c.secret))
		_, _ = mac.Write(ev.body)
		header.Set("X-Signature", "sha1="+hex.EncodeToString(mac.Sum(nil)))
	}
	if c.apiPort != 0 {
		header.Set("X-API-Port", strconv.FormatInt(int64(c.apiPort), 10))
	}

	// see https://stackoverflow.com/questions/31337891/net-http-http-contentlength-222-with-body-length-0
	// we should create a new request for every single post trial
	req, err := http.NewRequest(http.MethodPost, c.addr, bytes.NewReader(ev.body))
	if err != nil {
		log.Warnf("上报 Event 数据到 %v 时创建请求失败: %v", c.addr, err)
		return nil
	}
	req.Header = header
	res, err := c.client.Do(req)
	if err != nil {
		if ev.retries >= c.MaxRetries {
			log.Warnf("上报 Event 数据 %s 到 %v 失败: %v 停止上报：已达重试上限", ev.body, c.addr, err)
			return nil
		}
		log.Warnf("上报 Event 数据到 %v 失败: %v 将进行第 %d 次重试", c.addr, err, ev.retries+1)
		return err
	}
	defer res.Body.Close()
	if ev.file != "" {
		_ = os.Remove(ev.file)
	}

	log.Debugf("上报Event数据 %s 到 %v", ev.body, c.addr)
	r, err := io.ReadAll(res.Body)
	if err != nil {
		return nil
	}
	if gjson.ValidBytes(r) {
		c.bot.CQHandleQuickOperation(gjson.ParseBytes(ev.body), gjson.ParseBytes(r))
	}
	return nil
}
