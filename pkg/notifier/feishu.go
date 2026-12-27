package notifier

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

const defaultTimeout = 5 * time.Second

type FeishuMessage struct {
	MsgType string `json:"msg_type"`
	Content struct {
		Text string `json:"text"`
	} `json:"content"`
}
type feishuResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

func SendFeishuAlert(webhook, text string) error {
	return SendFeishuAlertWithClient(nil, webhook, text)
}
func SendFeishuAlertWithClient(httpClient *http.Client, webhook, text string) error {
	if webhook == "" {
		return fmt.Errorf("飞书webhook为空")
	}
	msg := FeishuMessage{
		MsgType: "text",
	}
	msg.Content.Text = text
	body, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("飞书序列化消息失败")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	resp, err := httpClient.Post(webhook, "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("飞书请求失败 %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("飞书返回错误码 %d", resp.StatusCode)
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("读取响应失败：%w", err)
	}
	var result feishuResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return fmt.Errorf("解析响应失败%w", err)
	}
	if result.Code != 0 {
		return fmt.Errorf("飞书解析业务码异常: code=%d,msg =%s", result.Code, result.Msg)
	}
	return nil
}
