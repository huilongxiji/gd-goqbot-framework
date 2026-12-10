package onebot

import (
	"context"
	"time"

	"goqbot/internal/botgo/dto"
	"goqbot/internal/botgo/dto/keyboard"
)

// OutImage 待发送的图片，URL 与 Base64 二选一
type OutImage struct {
	URL    string // http/https 链接，由 QQ 拉取
	Base64 string // base64 原始数据（不含 data: 前缀），走 FileData 直传
}

// OutMedia 待发送的富媒体（视频/语音/文件），URL 与 Base64 二选一。
// Base64 承载本地/内联数据，据其大小决定走简单 JSON 上传还是分片上传。
type OutMedia struct {
	URL      string // http/https 链接，由 QQ 拉取
	Base64   string // base64 原始数据（不含 data: 前缀），走 FileData 直传或分片上传
	FileName string // 文件名（含扩展名），file_type=4 透传；分片上传必填
}

// PartKind 消息段类型
type PartKind int

const (
	PartText     PartKind = iota // 文本（含 <qqbot-at-user id="" /> 或 <@openid> 形式的 at）
	PartImage                    // 图片
	PartMarkdown                 // markdown(+可选 keyboard)
	PartVideo                    // 视频 file_type=2
	PartRecord                   // 语音 file_type=3
	PartFile                     // 文件 file_type=4
	PartCard                     // 图文卡片 msg_type=8
)

// MessagePart 一个有序消息段，对应一条独立 QQ 消息
type MessagePart struct {
	Kind     PartKind
	Text     string                    // PartText
	Image    OutImage                  // PartImage
	Media    OutMedia                  // PartVideo/PartRecord/PartFile
	Markdown *dto.Markdown             // PartMarkdown
	Keyboard *keyboard.MessageKeyboard // PartMarkdown 自带的按钮（可选），优先于 OutMessage.Keyboard
	Card     *dto.MessageCard          // PartCard
}

// SendNote 解析阶段留给发消息日志框的嵌套说明（不参与发送）。
type SendNote struct {
	Title   string // 动作名，如 reply
	Content string // 默认展示的一句内容
	Fail    bool
	ID      int64
	Cached  bool
	Passive bool
	HasRef  bool
}

// OutMessage 已解析、openid 已就绪的发送请求，Parts 保持 OneBot 段的原始顺序
type OutMessage struct {
	MsgID    string // 被动回复目标 QQ msg_id，可空；用于占用被动回复窗口（群聊、私聊都是 60 分钟）
	EventID  string // 被动回复目标 event_id（互动事件），可空；与 MsgID 二选一，都空=主动消息
	RefMsgID string // 引用回复目标 QQ msg_id，可空；置入 message_reference 渲染「引用」气泡
	IsWakeup bool   // 单聊互动召回消息：与 MsgID/EventID 互斥，仅 C2C 生效
	// Keyboard 独立 keyboard 段解析出的消息按钮，挂在最后一条发出的消息上（文本/图片/富媒体/卡片/markdown 均可）；
	// markdown 段自带的 keyboard 优先于它
	Keyboard *keyboard.MessageKeyboard
	Stream   *dto.Stream // 流式消息信息，仅 C2C 生效；非空时走独立接口 stream_messages（内容取 Parts 里的文本/markdown）
	// StreamRemainLen 流式发送后由 sender 回填：平台返回的 remain_msg_len（剩余可写字符数），-1 表示未知
	StreamRemainLen int
	Parts           []MessagePart
	Notes           []SendNote // 仅日志：reply 等随消息发送的动作说明
	// reply 段命中的原消息（场景、群、发送者），发送前用来核对被动 msg_id 能不能用在这个会话
	reply *replyTarget
	// reply 段里的 message_id（不论是否命中缓存），发送失败时告诉插件这是在回复哪条消息
	replyID int64
}

// replyTarget reply 段引用的那条消息的来源
type replyTarget struct {
	scene       string // group / c2c
	groupOpenID string
	userOpenID  string
	msgID       string    // 原消息的 QQ msg_id
	at          time.Time // 原消息收到的时间
	outbound    bool      // 机器人自己发的消息，不能当被动凭证
}

// HasContent 是否有可发送内容。流式末帧可能没有文本，只要带了 Stream 也算有内容。
func (m *OutMessage) HasContent() bool {
	return len(m.Parts) > 0 || m.Stream != nil
}

// MessageSender 实际调用 QQ openapi 发送/撤回消息，由 qq.Client 注入实现
type MessageSender interface {
	// SendGroup 向群发送消息，返回 QQ 侧消息 id 与本条 REFIDX（回包 ext_info.ref_idx，可空）
	SendGroup(ctx context.Context, groupOpenID string, msg *OutMessage) (qqMsgID, refIdx string, err error)
	// SendC2C 向单聊用户发送消息，返回 QQ 侧消息 id 与本条 REFIDX（回包 ext_info.ref_idx，可空）
	SendC2C(ctx context.Context, userOpenID string, msg *OutMessage) (qqMsgID, refIdx string, err error)
	// RetractGroup 撤回一条群消息
	RetractGroup(ctx context.Context, groupOpenID, qqMsgID string) error
	// RetractC2C 撤回一条单聊消息
	RetractC2C(ctx context.Context, userOpenID, qqMsgID string) error
	// AckInteraction 回执互动事件（按钮点击），code 为回执结果码
	AckInteraction(ctx context.Context, interactionID string, code int) error

	// GetGroupInfo 获取群基本信息（白名单）
	GetGroupInfo(ctx context.Context, groupOpenID string) (*GroupInfo, error)
	// GetUserInfo 获取用户信息（/v2/users/{user_openid}/info），返回官方响应的全部字段
	GetUserInfo(ctx context.Context, userOpenID string) (map[string]any, error)
	// GetGroupBotState 获取机器人群内状态（白名单）
	GetGroupBotState(ctx context.Context, groupOpenID string) (*GroupBotState, error)
	// GetGroupMembers 获取群成员列表（白名单；每次最多 30 条，cursor 分页）
	GetGroupMembers(ctx context.Context, groupOpenID string, cursor string) (*GroupMemberList, error)
	// GetGroupMember 获取指定群成员信息（白名单）
	GetGroupMember(ctx context.Context, groupOpenID, memberOpenID string) (*GroupMember, error)
	// GetGroupJoinRequests 拉取入群申请列表（需群管理员）
	GetGroupJoinRequests(ctx context.Context, groupOpenID string, cursor string, limit int) (*JoinRequestList, error)
	// ApproveGroupJoinRequest 审批入群申请（需群管理员）
	ApproveGroupJoinRequest(ctx context.Context, groupOpenID, memberOpenID, joinRequestID, op, rejectReason string, blacklist bool) error
	// GetGroupMute 查询群禁言状态（需群管理员）
	GetGroupMute(ctx context.Context, groupOpenID string) (*RestrictChatSetting, error)
	// SetGroupMute 设置群成员禁言（需群管理员；单次最多 20 人）
	SetGroupMute(ctx context.Context, groupOpenID string, ops []MuteOp) error
	// BatchRemoveGroupMembers 群成员批量移除（白名单；单次最多 20 人），blacklist=true 时同时拉黑
	BatchRemoveGroupMembers(ctx context.Context, groupOpenID string, memberOpenIDs []string, blacklist bool) (*dto.BatchRemoveMembersResp, error)
	// GetGroupBlacklist 群黑名单查询（白名单；单页最多 100）
	GetGroupBlacklist(ctx context.Context, groupOpenID, cursor string, limit int) (*dto.GroupBlacklist, error)
	// SetGroupBlacklist 群黑名单操作（白名单；op=add/del，单次最多 20 人）
	SetGroupBlacklist(ctx context.Context, groupOpenID, op string, memberOpenIDs []string) (*dto.SetGroupBlacklistResp, error)
	// SendC2CInputNotify 单聊「对方正在输入」状态（msg_type=6），持续 seconds 秒（1-60）；msgID/eventID 为被动凭证，可空
	SendC2CInputNotify(ctx context.Context, userOpenID, msgID, eventID string, seconds int) error

	// GetMenu 查询全局自定义菜单
	GetMenu(ctx context.Context) (*dto.MenuGetResp, error)
	// SetMenu 修改全局自定义菜单（整体覆盖）
	SetMenu(ctx context.Context, req *dto.MenuPutReq) (*dto.VersionResp, error)
	// ListCommandPanels 查询指令面板列表
	ListCommandPanels(ctx context.Context, pager *dto.PanelListPager) (*dto.PanelListResp, error)
	// GetCommandPanel 查询指令面板详情
	GetCommandPanel(ctx context.Context, panelID string) (*dto.PanelDetail, error)
	// CreateCommandPanel 创建指令面板
	CreateCommandPanel(ctx context.Context, req *dto.PanelCreateReq) (*dto.PanelCreateResp, error)
	// SetCommandPanel 修改指令面板（整体覆盖）
	SetCommandPanel(ctx context.Context, panelID string, req *dto.PanelPutReq) (*dto.VersionResp, error)
	// DeleteCommandPanel 删除指令面板
	DeleteCommandPanel(ctx context.Context, panelID string) error
	// SetCommandPanelTarget 修改指令面板关联对象（仅 specific 面板）
	SetCommandPanelTarget(ctx context.Context, panelID string, req *dto.PanelTargetReq) error
	// UploadMediaImage 上传素材图片，返回 qqbot-media:// 引用链接；force=false 时同内容且未过期的素材直接复用
	UploadMediaImage(ctx context.Context, m OutMedia, force bool) (*MediaImageInfo, error)
	// FindMediaImages 按 image_id / 内容 sha1 / 文件名查询素材（以官方列表为准，过滤掉已删除/已过期的）
	FindMediaImages(ctx context.Context, q MediaImageQuery) ([]*MediaImageInfo, error)
	// ListMediaImages 查询素材图片列表（cursor 分页）
	ListMediaImages(ctx context.Context, pager *dto.MediaImageListPager) (*dto.MediaImageList, error)
	// DeleteMediaImage 删除素材图片（同时清理本地上传记录）
	DeleteMediaImage(ctx context.Context, imageID string) error
}

// MediaImageInfo 素材图片（官方列表信息合并本地上传记录）
type MediaImageInfo struct {
	ImageID    string   `json:"image_id"`
	URL        string   `json:"url"`                   // qqbot-media:// 引用链接
	FileName   string   `json:"file_name"`             // 官方记录的文件名
	LocalNames []string `json:"local_names,omitempty"` // 上传 / 复用时传入过的原始文件名（本地文件名 / QQ 下发 file_name）
	SHA1       string   `json:"sha1,omitempty"`        // 内容 sha1；仅框架上传过的素材有
	PreviewURL string   `json:"preview_url,omitempty"`
	CreatedAt  int64    `json:"created_at,omitempty"` // Unix 秒
	ExpiresAt  int64    `json:"expires_at,omitempty"` // Unix 秒；每次被消息引用后官方会顺延
	Cached     bool     `json:"cached"`               // true=命中已有素材，未重复上传
}

// MediaImageQuery 素材查询条件，三者至少填一个，同时填写时需全部满足
type MediaImageQuery struct {
	ImageID  string // 官方素材 ID
	SHA1     string // 图片内容 sha1（hex）
	FileName string // 本地文件名 / QQ 下发 file_name / 入站图片段的 <md5>.image
}

// GroupInfo 群基本信息（OneBot 侧视图）
type GroupInfo struct {
	GroupOpenID     string
	GroupName       string
	GroupFingerMemo string
	GroupClassText  string
	GroupTags       []string
	GroupMemberNum  int
}

// GroupBotState 机器人群内状态
type GroupBotState struct {
	MemberOpenID      string
	JoinedAt          string
	AllowProactiveMsg bool
	RecvMsgSetting    string
	MemberRole        string
}

// GroupMemberList 群成员列表
type GroupMemberList struct {
	Members    []GroupMember
	NextCursor string
}

// GroupMember 群成员信息
type GroupMember struct {
	MemberOpenID string
	Username     string
	MemberRole   string
	Bot          bool
	JoinedAt     string
	UnionOpenID  string
}

// JoinRequestList 入群申请列表
type JoinRequestList struct {
	List       []JoinRequest
	NextCursor string
}

// JoinRequest 单条入群申请
type JoinRequest struct {
	JoinRequestID string
	RiskTips      string
	UnionOpenID   string
	MemberOpenID  string
	Username      string
	ApplyAt       string
	ApplySource   string
	InvitedBy     string
	Bot           bool
	VerifyMessage string
	VerifyMethod  string
}

// RestrictChatSetting 群禁言状态
type RestrictChatSetting struct {
	GlobalMode string
	Members    []MemberMute
}

// MemberMute 成员禁言项
type MemberMute struct {
	MemberOpenID string
	MuteExpireAt string
	Username     string
	UnionOpenID  string
}

// MuteOp 成员禁言操作
type MuteOp struct {
	Op           string // add / update / del
	MemberOpenID string
	MuteExpireAt string // RFC3339；op=del 时可空
}

// GatewayInfo /gateway/bot 返回的 ws 接入点频控信息
type GatewayInfo struct {
	URL            string // ws 接入点 URL
	Shards         uint32 // 建议分片数
	Total          uint32 // 每日可建连总次数
	Remaining      uint32 // 当前剩余可建连次数
	ResetAfter     uint32 // 距离配额重置的秒数
	MaxConcurrency uint32 // 每 5s 允许的最大并发建连数
	Fallback       bool   // /gateway/bot 不可用、改用了 /gateway：只有 url，其余是默认值
}

// GatewayQuerier 查询 /gateway/bot 网关频控信息，由 qq.Client 注入实现
type GatewayQuerier func(ctx context.Context) (*GatewayInfo, error)
