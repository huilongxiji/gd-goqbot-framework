// Package v1 是 openapi v1 版本的实现。
package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-resty/resty/v2" // resty 是一个优秀的 rest api 客户端，可以极大的减少开发基于 rest 标准接口求请求的封装工作量
	"golang.org/x/oauth2"
	"goqbot/internal/botgo/constant"
	"goqbot/internal/botgo/dto"
	"goqbot/internal/botgo/errs"
	"goqbot/internal/botgo/log"
	"goqbot/internal/botgo/openapi"
	"goqbot/internal/botgo/token"
	"goqbot/internal/botgo/version"
)

// MaxIdleConns 默认指定空闲连接池大小
const MaxIdleConns = 3000

type openAPI struct {
	appID       string
	tokenSource oauth2.TokenSource
	timeout     time.Duration

	sandbox bool // 请求沙箱环境
	debug   bool // debug 模式，调试sdk时候使用

	traceMu     sync.RWMutex // 保护 lastTraceID
	lastTraceID string       // lastTraceID id

	restyClient *resty.Client // resty client 复用
}

// Setup 注册
func Setup() {
	openapi.Register(openapi.APIv1, &openAPI{})
}

// Version 创建当前版本
func (o *openAPI) Version() openapi.APIVersion {
	return openapi.APIv1
}

// TraceID 获取 lastTraceID id
func (o *openAPI) TraceID() string {
	o.traceMu.RLock()
	defer o.traceMu.RUnlock()
	return o.lastTraceID
}

// Setup 生成一个实例
func (o *openAPI) Setup(botAppID string, tokenSource oauth2.TokenSource, inSandbox bool) openapi.OpenAPI {
	api := &openAPI{
		appID:       botAppID,
		tokenSource: tokenSource,
		timeout:     5 * time.Second,
		sandbox:     inSandbox,
	}
	api.setupClient(botAppID) // 初始化可复用的 client
	return api
}

// WithTimeout 设置请求接口超时时间
func (o *openAPI) WithTimeout(duration time.Duration) openapi.OpenAPI {
	o.restyClient.SetTimeout(duration)
	return o
}

// SetDebug 设置调试模式, 输出更多过程日志
func (o *openAPI) SetDebug(debug bool) openapi.OpenAPI {
	o.restyClient.Debug = debug
	return o
}

// Transport 透传请求
func (o *openAPI) Transport(ctx context.Context, method, url string, body interface{}) ([]byte, error) {
	resp, err := o.request(ctx).SetBody(body).Execute(method, url)
	return resp.Body(), err
}

// 初始化 client
func (o *openAPI) setupClient(appID string) {
	o.restyClient = resty.New().
		SetTransport(createTransport(nil, MaxIdleConns)). // 自定义 transport
		SetLogger(log.DefaultLogger).
		SetDebug(o.debug).
		SetTimeout(o.timeout).
		SetHeader("User-Agent", version.String()).
		SetHeader("X-Union-Appid", appID).
		SetPreRequestHook(
			func(_ *resty.Client, request *http.Request) error {
				// 执行请求前过滤器
				// 由于在 `OnBeforeRequest` 的时候，request 还没生成，所以 filter 不能使用，所以放到 `PreRequestHook`
				return openapi.DoReqFilterChains(request, nil)
			},
		).
		OnBeforeRequest(
			func(_ *resty.Client, req *resty.Request) error {
				tk, err := o.tokenSource.Token()
				if err != nil {
					log.Errorf("[setupClient] retrieve token failed:%s", err)
					return err
				}
				// 写到单次请求上而非共享 restyClient，避免并发请求互相覆盖产生竞态
				req.SetAuthScheme(tk.TokenType)
				log.Debugf("token type:%s", tk.TokenType)
				req.SetAuthToken(tk.AccessToken)
				return nil
			},
		).
		// 设置请求之后的钩子，打印日志，判断状态码
		OnAfterResponse(
			func(_ *resty.Client, resp *resty.Response) error {
				if log.InfoEnabled() {
					log.Infof("%v", respInfo(resp))
				}
				// 执行请求后过滤器
				if err := openapi.DoRespFilterChains(resp.Request.RawRequest, resp.RawResponse); err != nil {
					return err
				}
				traceID := resp.Header().Get(constant.HeaderTraceID)
				o.traceMu.Lock()
				o.lastTraceID = traceID
				o.traceMu.Unlock()
				// 非成功含义的状态码，需要返回 error 供调用方识别
				if !openapi.IsSuccessStatus(resp.StatusCode()) {
					o.handleError(resp)
					return errs.New(resp.StatusCode(), string(resp.Body()), traceID)
				}
				return nil
			},
		)
}

// request 每个请求，都需要创建一个 request
func (o *openAPI) request(ctx context.Context) *resty.Request {
	return o.restyClient.R().SetContext(ctx)
}

// GetAppID 获取接口地址，会处理沙箱环境判断
func (o *openAPI) GetAppID() string {
	if o == nil {
		return ""
	}
	return o.appID
}

// errBody 请求出错情况下的body结构
type errBody struct {
	Message string `json:"message"`  // 错误原因
	Code    int    `json:"code"`     // 错误码，后续废弃
	ErrCode int    `json:"err_code"` // 错误码
	TraceID string `json:"trace_id"` // 服务端traceID, 用于问题排查
}

// handleError 处理openapi调用失败的情况
func (o *openAPI) handleError(resp *resty.Response) {
	var b errBody
	err := json.Unmarshal(resp.Body(), &b)
	if err != nil {
		log.Errorf("parse errBody fail, err:%v, body:%s", err, string(resp.Body()))
		return
	}
	if b.ErrCode == errs.APICodeTokenExpireOrNotExist || b.Code == errs.APICodeTokenExpireOrNotExist {
		log.Errorf("token expire or not exist, update token")
		token.InvalidateToken(o.tokenSource)
		_, _ = o.tokenSource.Token()
	}
}

const maxOpenAPILogBody = 4096

// sanitizeReqBodyForLog 仅在调试日志输出时序列化请求体，省略富媒体 file_data 大体积 base64 并截断超长正文
func sanitizeReqBodyForLog(body any) string {
	if rm, ok := body.(*dto.RichMediaMessage); ok && rm != nil && len(rm.FileData) > 128 {
		cp := *rm
		cp.FileData = fmt.Sprintf("<base64 %d bytes>", len(rm.FileData))
		body = &cp
	}
	b, _ := json.Marshal(body)
	return clipLogBody(string(b))
}

func clipLogBody(s string) string {
	if len(s) <= maxOpenAPILogBody {
		return s
	}
	return strings.ToValidUTF8(s[:maxOpenAPILogBody], "") + "…[已截断]"
}

// respInfo 用于输出日志的时候格式化数据
func respInfo(resp *resty.Response) string {
	return fmt.Sprintf(
		"[OPENAPI]%v %v, traceID:%v, status:%v, elapsed:%v req: %v, resp: %v",
		resp.Request.Method,
		resp.Request.URL,
		resp.Header().Get(constant.HeaderTraceID),
		resp.Status(),
		resp.Time(),
		sanitizeReqBodyForLog(resp.Request.Body),
		clipLogBody(string(resp.Body())),
	)
}
func createTransport(localAddr net.Addr, idleConns int) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   60 * time.Second,
		KeepAlive: 60 * time.Second,
	}
	if localAddr != nil {
		dialer.LocalAddr = localAddr
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          idleConns,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConnsPerHost:   idleConns,
		MaxConnsPerHost:       idleConns,
	}
}
