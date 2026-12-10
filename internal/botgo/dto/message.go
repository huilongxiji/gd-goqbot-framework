package dto

import "encoding/json"

// Message 消息结构体定义
type Message struct {
	// 消息ID
	ID string `json:"id"`
	// 子频道ID
	ChannelID string `json:"channel_id"`
	// 频道ID
	GuildID string `json:"guild_id"`
	// 群ID
	GroupID string `json:"group_id"`
	// 群 openid（群消息事件字段名 group_openid）
	GroupOpenID string `json:"group_openid,omitempty"`

	// 内容
	Content string `json:"content"`
	// 发送时间
	Timestamp Timestamp `json:"timestamp"`
	// 消息编辑时间
	EditedTimestamp Timestamp `json:"edited_timestamp"`
	// 是否@all
	MentionEveryone bool `json:"mention_everyone"`
	// 消息发送方
	Author *User `json:"author"`
	// 消息发送方Author的member属性，只是部分属性
	Member *Member `json:"member"`
	// 附件
	Attachments []*MessageAttachment `json:"attachments"`
	// 结构化消息-embeds
	Embeds []*Embed `json:"embeds"`
	// 消息中的提醒信息(@)列表
	Mentions []*User `json:"mentions"`
	// ark 消息
	Ark *Ark `json:"ark"`
	// 私信消息
	DirectMessage bool `json:"direct_message"`
	// 子频道 seq，用于消息间的排序，seq 在同一子频道中按从先到后的顺序递增，不同的子频道之前消息无法排序
	SeqInChannel string `json:"seq_in_channel"`
	// 引用的消息
	MessageReference *MessageReference `json:"message_reference,omitempty"`
	// 发消息回包扩展信息（含本条消息的 ref_idx，供后续引用机器人自己发的消息）
	ExtInfo *MessageExtInfo `json:"ext_info,omitempty"`
	// 私信场景下，该字段用来标识从哪个频道发起的私信
	SrcGuildID string `json:"src_guild_id"`
	// 上传富媒体文件后返回的文件信息。 注意以群或者C2C消息上传后， 同类型可以重复使用，不同类型需要不能使用。
	FileInfo []byte `json:"file_info,omitempty"`
	// 上传富媒体文件后的有效期, 单位:秒, 在有效期内可以重复使用。
	TTL uint `json:"ttl,omitempty"`
	// 消息场景描述
	MessageScene MessageScene `json:"message_scene,omitempty"`
	// QQ 数字消息类型：0=普通,103=引用最近N条消息（与 OneBot 的 message_type 语义无关）
	QQMessageType int `json:"message_type,omitempty"`
	// 引用消息元素（最近N条消息正文等），仅在 message_type=103 等场景出现
	MsgElements []*MsgElement `json:"msg_elements,omitempty"`
	// 结构化卡片消息（用户分享的链接、小程序、位置、名片、群相册等）：
	// {prompt, ark_type, ark_name, fields}，原样保留，转成 OneBot json 段和事件的 ark_data 字段
	ArkData json.RawMessage `json:"ark_data,omitempty"`
}

// MsgElement 引用消息元素（QQ message_type=103 的 msg_elements 项）
// 103 引用消息时：被引用的是普通消息，这里是它的 msg_idx（REFIDX_...）、正文和附件；
// 被引用的消息本身也引用了别的消息时，content 是「=== 消息 1 ===」格式的摘要。
type MsgElement struct {
	MsgIdx      string               `json:"msg_idx,omitempty"`      // 被引用消息的引用索引（REFIDX_...）
	Author      *User                `json:"author,omitempty"`       // 该元素对应消息的发送者
	MessageType int                  `json:"message_type,omitempty"` // 0 文本 / 3 卡片 / 101 平行消息 / 102 聊天记录 / 103 引用消息
	Content     string               `json:"content,omitempty"`
	Attachments []*MessageAttachment `json:"attachments,omitempty"`
	ArkData     any                  `json:"ark_data,omitempty"`
	MsgElements []*MsgElement        `json:"msg_elements,omitempty"` // 嵌套的元素
}

// Embed 结构
type Embed struct {
	Title       string                `json:"title,omitempty"`
	Description string                `json:"description,omitempty"`
	Prompt      string                `json:"prompt"` // 消息弹窗内容，消息列表摘要
	Thumbnail   MessageEmbedThumbnail `json:"thumbnail,omitempty"`
	Fields      []*EmbedField         `json:"fields,omitempty"`
}

// MessageEmbedThumbnail embed 消息的缩略图对象
type MessageEmbedThumbnail struct {
	URL string `json:"url"`
}

// EmbedField Embed字段描述
type EmbedField struct {
	Name  string `json:"name,omitempty"`
	Value string `json:"value,omitempty"`
}

// MessageAttachment 附件定义
type MessageAttachment struct {
	URL          string `json:"url,omitempty"`
	FileName     string `json:"filename,omitempty"`
	Height       int    `json:"height,omitempty"`
	Size         int    `json:"size,omitempty"`
	Width        int    `json:"width,omitempty"`
	ContentType  string `json:"content_type,omitempty"`   // voice:语音, image/xxx: 图片 video/xxx: 视频
	VoiceWavURL  string `json:"voice_wav_url,omitempty"`  // 语音：官方把 SILK 转好的 WAV 地址（浏览器、播放器能直接播放）
	AsrReferText string `json:"asr_refer_text,omitempty"` // 语音：官方的语音识别参考文字
}

// MessageReactionUsers 消息表情表态用户列表
type MessageReactionUsers struct {
	Users  []*User `json:"users,omitempty"`
	Cookie string  `json:"cookie,omitempty"`
	IsEnd  bool    `json:"is_end,omitempty"`
}

// MessageScene 消息场景
type MessageScene struct {
	Source       string   `json:"source,omitempty"`        // 消息来源, realtime_voice: 实时通话场景, ai_search: AI搜索 其它默认为AIO消息
	CallbackData string   `json:"callback_data,omitempty"` // 回调数据
	Ext          []string `json:"ext,omitempty"`           // 扩展信息：msg_idx / ref_msg_idx 等
}

// MessageExtInfo 发消息接口回包的扩展信息
type MessageExtInfo struct {
	RefIdx string `json:"ref_idx,omitempty"` // 本条消息的引用索引（REFIDX_...），对应入站 ext 的 msg_idx
}
