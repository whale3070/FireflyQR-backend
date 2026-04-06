package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"whale-vault/relay/internal/config"
)

// =============================================================================
// HTTP JSON 响应工具
// 原先散落在 auth.go / relay.go / factory.go / mint.go / main.go 各自一套，
// 现在统一到这里。各 handler 的 sendJSON 方法已删除，改用这些包级函数。
// =============================================================================

// WriteJSON 写入任意 JSON 响应（带 Content-Type 和状态码）
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("❌ JSON编码失败: %v", err)
	}
}

// WriteOK 写入成功响应，固定格式 {ok:true, data:...}
func WriteOK(w http.ResponseWriter, data any) {
	WriteJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": data,
	})
}

// WriteErr 写入错误响应，固定格式 {ok:false, code:..., error:...}
func WriteErr(w http.ResponseWriter, httpStatus int, code string, msg string) {
	WriteJSON(w, httpStatus, map[string]any{
		"ok":    false,
		"code":  code,
		"error": msg,
	})
}

// WriteErrWithDebug 写入错误响应，附带 cast 调试信息（mint 路径专用）
func WriteErrWithDebug(w http.ResponseWriter, code string, msg string, castStderr string) {
	body := map[string]any{
		"ok":    false,
		"code":  code,
		"error": msg,
	}
	if castStderr != "" {
		debug := strings.TrimSpace(castStderr)
		if len(debug) > 500 && !config.Global.DebugCast {
			debug = debug[:500] + "..."
		}
		body["cast_stderr"] = debug
	}
	if strings.Contains(strings.ToLower(msg), "null response") {
		body["hint"] = "RPC 返回了空：请检查 .env 中 RPC_URL 是否可访问、链是否正确；在服务器上执行 cast chain-id --rpc-url $RPC_URL 复现"
	}
	WriteJSON(w, http.StatusBadRequest, body)
}

// =============================================================================
// 地址/字节工具
// isHexLowerOrUpper 原在 auth.go；IsHexAddress / IsBytes32 原在 main.go。
// =============================================================================

// IsHexAddress 校验是否为合法 EVM 地址（0x + 40 位 hex）
func IsHexAddress(s string) bool {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "0x") || len(s) != 42 {
		return false
	}
	for _, ch := range s[2:] {
		if !isHexChar(ch) {
			return false
		}
	}
	return true
}

// IsBytes32 校验是否为合法 bytes32（0x + 64 位 hex）
func IsBytes32(s string) bool {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "0x") || len(s) != 66 {
		return false
	}
	for _, ch := range s[2:] {
		if !isHexChar(ch) {
			return false
		}
	}
	return true
}

// isHexLowerOrUpper 校验字符串是否全为 hex 字符（不要求 0x 前缀）
// auth.go 内部使用，保留小写（包私有）
func isHexLowerOrUpper(s string) bool {
	for _, ch := range s {
		if !isHexChar(ch) {
			return false
		}
	}
	return true
}

func isHexChar(ch rune) bool {
	return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')
}

// FirstNonEmpty 返回第一个非空字符串（原在 auth.go）
func FirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
