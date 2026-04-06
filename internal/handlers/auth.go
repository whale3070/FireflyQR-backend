package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"whale-vault/relay/internal/config"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/redis/go-redis/v9"
)

// =============================================================================
// AuthHandler — 身份验证（verify / get-binding / check-admin-access）
// Relayer 钱包池已移至 relayer.go
// 工具函数（WriteJSON / IsHexAddress 等）已移至 common.go
// =============================================================================

type AuthHandler struct {
	RDB    *redis.Client
	Client interface{} // ethclient.Client，此处用 interface{} 避免循环依赖，实际传 *ethclient.Client
}

func NewAuthHandler(rdb *redis.Client, client interface{}) *AuthHandler {
	return &AuthHandler{RDB: rdb, Client: client}
}

// ==============================
// GET /secret/get-binding?codeHash=...
// 返回：address/privateKey/role/book_address
// ==============================
func (h *AuthHandler) GetBinding(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.sendJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	log.Printf("🔔 [REQ] %s %s | From: %s", r.Method, r.URL.Path, r.RemoteAddr)

	raw := strings.TrimSpace(r.URL.Query().Get("codeHash"))
	codeHash, err := normalizeCodeHash(raw)
	if err != nil {
		h.sendJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	keysToTry := []string{"vault:bind:" + codeHash, "vault:bind:0x" + codeHash}

	var (
		bindData map[string]string
		hitKey   string
	)
	for _, k := range keysToTry {
		data, e := h.RDB.HGetAll(ctx, k).Result()
		if e == nil && len(data) > 0 {
			bindData = data
			hitKey = k
			break
		}
	}

	if h.isCodeMinted(ctx, codeHash) {
		role := h.determineRole(ctx, codeHash)
		address := ""
		if len(bindData) > 0 {
			address = strings.TrimSpace(FirstNonEmpty(bindData["address"], bindData["addr"]))
		}
		bookAddress := h.resolveBookAddress(ctx, codeHash, bindData)
		h.sendJSON(w, http.StatusOK, map[string]any{
			"ok": true, "role": role, "status": "used",
			"book_address": bookAddress, "address": address,
			"message": "该码已领取过，仅可查看",
		})
		return
	}

	if h.isCodeUsed(ctx, codeHash) {
		roleUsed := h.determineRole(ctx, codeHash)
		addressUsed := ""
		if len(bindData) > 0 {
			addressUsed = strings.TrimSpace(FirstNonEmpty(bindData["address"], bindData["addr"]))
		}
		bookAddressUsed := h.resolveBookAddress(ctx, codeHash, bindData)
		h.sendJSON(w, http.StatusOK, map[string]any{
			"ok": true, "role": roleUsed, "status": "used",
			"book_address": bookAddressUsed, "address": addressUsed,
			"message": "该码已领取过，仅可查看",
		})
		return
	}

	role := h.determineRole(ctx, codeHash)

	if len(bindData) == 0 {
		if role == "reader" {
			addr, privHex, genErr := h.ensureReaderBinding(ctx, codeHash)
			if genErr != nil {
				log.Printf("❌ GetBinding: ensureReaderBinding failed codeHash=%s err=%v", codeHash, genErr)
				h.sendJSON(w, http.StatusInternalServerError, map[string]any{
					"ok": false, "error": "生成读者绑定失败: " + genErr.Error(),
				})
				return
			}
			bookAddress := h.resolveBookAddress(ctx, codeHash, nil)
			h.sendJSON(w, http.StatusOK, map[string]any{
				"ok": true, "role": "reader", "book_address": bookAddress,
				"address": addr, "privateKey": privHex,
				"_hit": "auto-generated", "status": "valid",
				"message": "读者激活码有效（已自动补齐绑定信息）",
			})
			return
		}
		log.Printf("❌ GetBinding: bind not found. role=%s codeHash=%s tried=%v", role, codeHash, keysToTry)
		h.sendJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "未找到绑定信息"})
		return
	}

	address := strings.TrimSpace(FirstNonEmpty(bindData["address"], bindData["addr"]))
	privateKey := strings.TrimSpace(FirstNonEmpty(bindData["privateKey"], bindData["private_key"]))
	bookAddress := h.resolveBookAddress(ctx, codeHash, bindData)

	resp := map[string]any{
		"ok": true, "role": role, "book_address": bookAddress,
		"address": address, "privateKey": privateKey, "_hit": hitKey,
	}
	if role == "reader" {
		resp["status"] = "valid"
		resp["message"] = "读者激活码有效"
	}
	log.Printf("✅ GetBinding: ok role=%s codeHash=%s addr=%s book=%s hit=%s", role, codeHash, address, bookAddress, hitKey)
	h.sendJSON(w, http.StatusOK, resp)
}

// resolveBookAddress: book_address 优先级
// 1) bindData[book_address/book_addr]
// 2) HGET vault:codes:book_addr <codeHash>
// 3) env CONTRACT_ADDR/BOOK_CONTRACT/BOOK_ADDRESS
func (h *AuthHandler) resolveBookAddress(ctx context.Context, codeHash string, bindData map[string]string) string {
	if bindData != nil {
		if v := strings.TrimSpace(FirstNonEmpty(
			bindData["book_address"], bindData["book_addr"],
			bindData["bookAddress"], bindData["bookAddr"],
		)); v != "" {
			return strings.ToLower(v)
		}
	}
	for _, c := range []string{"0x" + codeHash, codeHash} {
		if v, err := h.RDB.HGet(ctx, "vault:codes:book_addr", c).Result(); err == nil {
			v = strings.TrimSpace(v)
			if v != "" && common.IsHexAddress(v) {
				return strings.ToLower(v)
			}
		}
	}
	bookAddress := FirstNonEmpty(
		config.Global.ContractAddr,
		config.Global.BookContract,
		config.Global.BookAddress,
	)
	if common.IsHexAddress(bookAddress) {
		return strings.ToLower(bookAddress)
	}
	return ""
}

// ==============================
// GET /secret/verify?codeHash=...
// ==============================
func (h *AuthHandler) Verify(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.sendJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	log.Printf("🔔 [REQ] %s %s | From: %s", r.Method, r.URL.Path, r.RemoteAddr)

	raw := strings.TrimSpace(r.URL.Query().Get("codeHash"))
	codeHash, err := normalizeCodeHash(raw)
	if err != nil {
		h.sendJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	if h.isCodeUsed(ctx, codeHash) || h.isCodeMinted(ctx, codeHash) {
		role := h.determineRole(ctx, codeHash)
		if role == "unknown" {
			role = "reader"
		}
		h.sendJSON(w, http.StatusOK, map[string]any{
			"ok": true, "role": role, "status": "used", "message": "该码已领取过，仅可查看",
		})
		return
	}

	role := h.determineRole(ctx, codeHash)
	if role == "unknown" {
		h.sendJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "无效的激活码"})
		return
	}

	address := ""
	for _, k := range []string{"vault:bind:" + codeHash, "vault:bind:0x" + codeHash} {
		for _, field := range []string{"address", "addr"} {
			if v, e := h.RDB.HGet(ctx, k, field).Result(); e == nil && strings.TrimSpace(v) != "" {
				address = strings.TrimSpace(v)
				break
			}
		}
		if address != "" {
			break
		}
	}

	resp := map[string]any{"ok": true, "role": role, "address": address, "status": "valid"}
	switch role {
	case "reader":
		resp["message"] = "读者身份验证成功"
	case "author":
		resp["message"] = "作者身份验证成功"
	case "publisher":
		resp["message"] = "出版商身份验证成功"
	}
	h.sendJSON(w, http.StatusOK, resp)
}

// ==============================
// GET /api/admin/check-access?address=0x...
// ==============================
func (h *AuthHandler) CheckAdminAccess(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		h.sendJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	log.Printf("🔔 [REQ] %s %s | From: %s", r.Method, r.URL.Path, r.RemoteAddr)

	address := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("address")))
	if address == "" {
		h.sendJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "缺少 address 参数"})
		return
	}
	if !common.IsHexAddress(address) {
		h.sendJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效的地址格式"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	isPublisher, _ := h.RDB.SIsMember(ctx, "vault:roles:publishers", address).Result()
	isAuthor, _ := h.RDB.SIsMember(ctx, "vault:roles:authors", address).Result()
	isAdmin, _ := h.RDB.SIsMember(ctx, "vault:roles:admins", address).Result()

	h.sendJSON(w, http.StatusOK, map[string]any{
		"ok": true, "hasAccess": isPublisher || isAuthor || isAdmin, "address": address,
		"roles": map[string]bool{"admin": isAdmin, "publisher": isPublisher, "author": isAuthor},
	})
}

// ==============================
// GET /secret/health
// ==============================
func (h *AuthHandler) Health(w http.ResponseWriter, r *http.Request) {
	h.sendJSON(w, http.StatusOK, map[string]any{
		"ok": true, "service": "vault-auth",
		"timestamp": time.Now().Unix(), "version": "bookaddr-fixed-1",
	})
}

// =============================================================================
// 内部辅助方法
// =============================================================================

func (h *AuthHandler) determineRole(ctx context.Context, codeHash string) string {
	cands := []string{codeHash, "0x" + codeHash}
	for _, c := range cands {
		if ok, _ := h.RDB.SIsMember(ctx, "vault:roles:publishers_codes", c).Result(); ok {
			return "publisher"
		}
	}
	for _, c := range cands {
		if ok, _ := h.RDB.SIsMember(ctx, "vault:roles:authors_codes", c).Result(); ok {
			return "author"
		}
	}
	for _, c := range cands {
		if ok, _ := h.RDB.SIsMember(ctx, "vault:codes:valid", c).Result(); ok {
			return "reader"
		}
	}
	return "unknown"
}

func (h *AuthHandler) isCodeMinted(ctx context.Context, codeHash string) bool {
	for _, c := range []string{codeHash, "0x" + codeHash} {
		if _, err := h.RDB.Get(ctx, "vault:code:minted:"+c).Result(); err == nil {
			return true
		}
	}
	return false
}

func (h *AuthHandler) isCodeUsed(ctx context.Context, codeHash string) bool {
	for _, c := range []string{codeHash, "0x" + codeHash} {
		if ok, _ := h.RDB.SIsMember(ctx, "vault:codes:used", c).Result(); ok {
			return true
		}
	}
	for _, c := range []string{"0x" + codeHash, codeHash} {
		if v, err := h.RDB.HGet(ctx, "vault:codes:"+c, "used").Result(); err == nil {
			v = strings.ToLower(strings.TrimSpace(v))
			if v == "true" || v == "1" || v == "yes" {
				return true
			}
		}
	}
	return false
}

func (h *AuthHandler) ensureReaderBinding(ctx context.Context, codeHash string) (string, string, error) {
	for _, k := range []string{"vault:bind:" + codeHash, "vault:bind:0x" + codeHash} {
		data, e := h.RDB.HGetAll(ctx, k).Result()
		if e == nil && len(data) > 0 {
			addr := strings.TrimSpace(FirstNonEmpty(data["address"], data["addr"]))
			pk := strings.TrimSpace(FirstNonEmpty(data["privateKey"], data["private_key"]))
			return addr, normalizePrivKey(pk), nil
		}
	}

	pk, err := crypto.GenerateKey()
	if err != nil {
		return "", "", err
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(pk.PublicKey).Hex())
	privHex := "0x" + hexNo0x(crypto.FromECDSA(pk))

	mapping := map[string]any{
		"address": addr, "private_key": strings.TrimPrefix(privHex, "0x"),
		"privateKey": privHex, "role": "reader", "generated_at": time.Now().Unix(),
	}
	pipe := h.RDB.Pipeline()
	pipe.HSet(ctx, "vault:bind:"+codeHash, mapping)
	pipe.HSet(ctx, "vault:bind:0x"+codeHash, mapping)
	_, err = pipe.Exec(ctx)
	if err != nil {
		return "", "", err
	}
	return addr, privHex, nil
}

// =============================================================================
// 包私有工具（仅此文件内部使用，避免与 common.go 重复导出）
// =============================================================================

func normalizeCodeHash(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("缺少 codeHash 参数")
	}
	s := strings.ToLower(strings.TrimPrefix(raw, "0x"))
	if len(s) != 64 || !isHexLowerOrUpper(s) {
		return "", fmt.Errorf("codeHash格式错误，应为64字符的十六进制字符串")
	}
	return s, nil
}

func normalizePrivKey(pk string) string {
	pk = strings.TrimSpace(pk)
	if pk == "" {
		return ""
	}
	if strings.HasPrefix(pk, "0x") {
		return pk
	}
	s := strings.ToLower(pk)
	if len(s) == 64 && isHexLowerOrUpper(s) {
		return "0x" + s
	}
	return pk
}

func hexNo0x(b []byte) string {
	return strings.TrimPrefix(strings.ToLower(common.Bytes2Hex(b)), "0x")
}

// sendJSON 含 CORS header（auth 接口需要）
func (h *AuthHandler) sendJSON(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS, PUT, DELETE")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("❌ JSON编码失败: %v", err)
	}
}

// DeriveAddressFromPrivateKey 从私钥派生地址
func DeriveAddressFromPrivateKey(privateKeyHex string) string {
	privateKey, err := crypto.HexToECDSA(strings.TrimPrefix(strings.TrimSpace(privateKeyHex), "0x"))
	if err != nil {
		return ""
	}
	return crypto.PubkeyToAddress(privateKey.PublicKey).Hex()
}

// ValidateSignature 验证以太坊签名
func ValidateSignature(address, message, signature string) bool {
	if !common.IsHexAddress(address) || signature == "" {
		return false
	}
	messageHash := crypto.Keccak256Hash([]byte(message))
	sigBytes := common.FromHex(signature)
	if len(sigBytes) != 65 {
		return false
	}
	recoveredPubKey, err := crypto.SigToPub(messageHash.Bytes(), sigBytes)
	if err != nil {
		return false
	}
	return strings.EqualFold(crypto.PubkeyToAddress(*recoveredPubKey).Hex(), address)
}
