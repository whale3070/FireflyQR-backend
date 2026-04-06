package handlers

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"whale-vault/relay/internal/config"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	gethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/redis/go-redis/v9"
)

type FactoryHandler struct {
	RDB     *redis.Client
	Client  *ethclient.Client
	ChainID *big.Int
}

// applyGasPriceBump 提高 gas price，避免链返回 "Priority is too low"
// 可选 env：GAS_PRICE_MULTIPLIER（如 1.5）、MIN_GAS_PRICE_WEI（最低 wei，避免 1 wei 被拒）
func applyGasPriceBump(suggested *big.Int) *big.Int {
	if suggested == nil {
		return suggested
	}
	// 乘数：默认 1.2，可设 GAS_PRICE_MULTIPLIER=1.5 等
	mult := 1.2
	if s := fmt.Sprintf("%v", config.Global.GasPriceMultiplier); s != "" {
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			mult = f
		}
	}
	// suggested * mult（用 big.Float 再取整）
	bf := new(big.Float).SetInt(suggested)
	bf.Mul(bf, big.NewFloat(mult))
	result, _ := bf.Int(nil)
	if result == nil {
		result = new(big.Int).Set(suggested)
	}
	// 最低 gas price（部分链 1 wei 会报 "Priority is too low: (1 vs 1)"）
	minWei := new(big.Int)
	if s := config.Global.MinGasPriceWei.String(); s != "" {
		minWei, _ = new(big.Int).SetString(s, 10)
	}
	if minWei == nil {
		minWei = big.NewInt(0)
	}
	// 未配置时：若建议价 ≤ 1 gwei，则至少用 1 gwei，避免被拒
	if minWei.Sign() == 0 && result.Cmp(big.NewInt(1e9)) <= 0 {
		minWei = big.NewInt(1e9)
	}
	if minWei.Sign() > 0 && result.Cmp(minWei) < 0 {
		result = minWei
	}
	return result
}

func (h *FactoryHandler) sendJSON(w http.ResponseWriter, code int, p interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(p)
}

// deployReceiptWaitDuration 等待部署交易上链的时间（默认 3 分钟，可通过 DEPLOY_RECEIPT_WAIT_SEC 调整）
func deployReceiptWaitDuration() time.Duration {
	sec := 180
	if s := fmt.Sprintf("%v", config.Global.DeployReceiptWaitSec); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 30 && n <= 3600 {
			sec = n
		}
	}
	return time.Duration(sec) * time.Second
}

// deployBookHandlerTimeout 整个 DeployBook 请求的 context 上限：须大于「发交易前耗时 + deployReceiptWaitDuration」
func deployBookHandlerTimeout() time.Duration {
	receipt := deployReceiptWaitDuration()
	// 预检、估 gas、签名、广播等预留
	extraSec := 120
	if s := fmt.Sprintf("%v", config.Global.DeployBookHandlerExtraSec); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 30 {
			extraSec = n
		}
	}
	return receipt + time.Duration(extraSec)*time.Second
}

// -----------------------------
// 请求体：匹配你前端 / curl 的 JSON
// -----------------------------
type DeployBookReq struct {
	Name      string `json:"name"`
	Symbol    string `json:"symbol"`
	Author    string `json:"author"`
	Serial    string `json:"serial"`
	Publisher string `json:"publisher"`
	// BaseURI 用于 deployBook 第 4 个参数；空则用 Serial 或 env BASE_URI
	BaseURI string `json:"baseUri,omitempty"`

	// 可选：如果你前端未来愿意传 codeHash，就不需要扫描 Redis
	CodeHash string `json:"codeHash,omitempty"`
}

func (h *FactoryHandler) DeployBook(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), deployBookHandlerTimeout())
	defer cancel()

	var req DeployBookReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.sendJSON(w, 400, map[string]interface{}{"ok": false, "error": "无效的参数格式: " + err.Error()})
		return
	}

	if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.Symbol) == "" || strings.TrimSpace(req.Author) == "" || strings.TrimSpace(req.Serial) == "" {
		h.sendJSON(w, 400, map[string]interface{}{"ok": false, "error": "name/symbol/author/serial 不能为空"})
		return
	}

	req.Publisher = strings.ToLower(strings.TrimSpace(req.Publisher))

	// -----------------------------
	// BACKEND 私钥（代付部署子合约）
	// -----------------------------
	factoryAddrStr := config.Global.FactoryAddr
	if !common.IsHexAddress(factoryAddrStr) {
		h.sendJSON(w, 500, map[string]interface{}{"ok": false, "error": "FACTORY_ADDR 未设置或格式不正确"})
		return
	}
	factoryAddr := common.HexToAddress(factoryAddrStr)

	backendPrivHex := config.Global.BackendPrivateKey
	backendPrivHex = strings.TrimPrefix(backendPrivHex, "0x")
	if backendPrivHex == "" {
		h.sendJSON(w, 500, map[string]interface{}{"ok": false, "error": "BACKEND_PRIVATE_KEY 未设置"})
		return
	}
	backendPriv, err := gethcrypto.HexToECDSA(backendPrivHex)
	if err != nil {
		h.sendJSON(w, 500, map[string]interface{}{"ok": false, "error": "BACKEND_PRIVATE_KEY 无效: " + err.Error()})
		return
	}
	backendAddr := gethcrypto.PubkeyToAddress(backendPriv.PublicKey)

	// -----------------------------
	// 链上 publisher 填谁（未传或未绑定则用 backend）
	// -----------------------------
	var publisherAddr common.Address
	if common.IsHexAddress(req.Publisher) {
		_, pubData, bindErr := h.getPublisherBind(ctx, req.CodeHash, req.Publisher)
		if bindErr == nil && strings.ToLower(strings.TrimSpace(pubData["role"])) == "publisher" {
			if addr := strings.ToLower(strings.TrimSpace(pubData["address"])); common.IsHexAddress(addr) && addr == strings.ToLower(req.Publisher) {
				publisherAddr = common.HexToAddress(req.Publisher)
			}
		}
	}
	if (publisherAddr == common.Address{}) {
		publisherAddr = backendAddr
		req.Publisher = strings.ToLower(backendAddr.Hex())
	}

	// -----------------------------
	// 1) 用 BACKEND_PRIVATE_KEY 代付部署子合约（调用工厂 deployBook，不扣 USDT）
	// -----------------------------
	txHash, err := h.deployByFactory(ctx, backendPriv, factoryAddr, req, publisherAddr)
	if err != nil {
		h.sendJSON(w, 500, map[string]interface{}{"ok": false, "error": "部署失败: " + err.Error()})
		return
	}

	// -----------------------------
	// 2) 等部署 receipt，解析新合约地址 bookAddr
	// -----------------------------
	txh := common.HexToHash(txHash)
	receipt, err := h.waitReceipt(ctx, txh, deployReceiptWaitDuration())
	if err != nil {
		reason := "部署交易未确认: " + err.Error()
		// 二次诊断：若 tx 在当前 RPC 的 txpool/链上都不可见，通常不是“纯等待时间短”，而是节点丢单/未传播。
		if txObj, _, txErr := h.Client.TransactionByHash(context.Background(), txh); txErr == nil && txObj != nil {
			reason += "（当前 RPC 可见该 tx，偏向链上确认慢；可调大 DEPLOY_RECEIPT_WAIT_SEC）"
		} else {
			reason += "（当前 RPC 未找到该 tx：更可能是节点丢单/传播失败/网络不一致，请检查 RPC 质量与 gas 策略）"
		}
		h.sendJSON(w, 500, map[string]interface{}{
			"ok":     false,
			"error":  reason,
			"txHash": txHash,
		})
		return
	}
	if receipt.Status != 1 {
		revertReason := ""
		if receipt.BlockNumber != nil {
			revertReason, _ = h.getDeployBookRevertReason(ctx, factoryAddr, req, backendAddr, receipt.BlockNumber)
		}
		errMsg := fmt.Sprintf("部署交易失败 status=%d", receipt.Status)
		if revertReason != "" {
			errMsg = errMsg + ": " + revertReason
		}
		h.sendJSON(w, 500, map[string]interface{}{"ok": false, "error": errMsg, "txHash": txHash})
		return
	}

	bookAddr, err := h.parseBookAddrFromReceipt(ctx, factoryAddr, receipt)
	if err != nil || (bookAddr == common.Address{}) {
		h.sendJSON(w, 500, map[string]interface{}{"ok": false, "error": "无法从 receipt 解析新书合约地址: " + err.Error(), "txHash": txHash})
		return
	}

	// -----------------------------
	// 3) 写入 Redis
	// -----------------------------
	if err := h.saveBookMeta(ctx, bookAddr, req); err != nil {
		h.sendJSON(w, 500, map[string]interface{}{"ok": false, "error": "写入 Redis 失败: " + err.Error(), "txHash": txHash, "bookAddr": strings.ToLower(bookAddr.Hex())})
		return
	}

	h.sendJSON(w, 200, map[string]interface{}{
		"ok":       true,
		"txHash":   txHash,
		"bookAddr": strings.ToLower(bookAddr.Hex()),
	})
}

// -----------------------------
// Redis：拿 publisher bind
// -----------------------------
func (h *FactoryHandler) getPublisherBind(ctx context.Context, codeHashRaw string, publisherLower string) (string, map[string]string, error) {
	// 1) 如果传了 codeHash：直接查
	ch := strings.ToLower(strings.TrimSpace(codeHashRaw))
	ch = strings.TrimPrefix(ch, "0x")
	if ch != "" {
		key := "vault:bind:" + ch
		data, err := h.RDB.HGetAll(ctx, key).Result()
		if err == nil && len(data) > 0 {
			return key, data, nil
		}
		return key, nil, errors.New("鉴权失败：找不到该出版社的密钥信息（按 codeHash）")
	}

	// 2) 没传 codeHash：按 publisher 地址扫描匹配
	target := strings.ToLower(strings.TrimSpace(publisherLower))
	iter := h.RDB.Scan(ctx, 0, "vault:bind:*", 200).Iterator()
	for iter.Next(ctx) {
		key := iter.Val()
		addr, _ := h.RDB.HGet(ctx, key, "address").Result()
		if strings.ToLower(strings.TrimSpace(addr)) == target {
			data, _ := h.RDB.HGetAll(ctx, key).Result()
			if len(data) > 0 {
				return key, data, nil
			}
		}
	}
	if err := iter.Err(); err != nil {
		return "", nil, fmt.Errorf("Redis 扫描失败: %v", err)
	}
	return "", nil, errors.New("鉴权失败：找不到该出版社的密钥信息（按 publisher 扫描）")
}

// -----------------------------
// ERC20 transfer (publisher 签名)
// -----------------------------
func (h *FactoryHandler) transferERC20(ctx context.Context, fromPriv *ecdsa.PrivateKey, token common.Address, to common.Address, amount *big.Int) (string, error) {
	erc20ABI, err := abi.JSON(strings.NewReader(`[{"inputs":[{"name":"to","type":"address"},{"name":"amount","type":"uint256"}],"name":"transfer","outputs":[{"name":"","type":"bool"}],"stateMutability":"nonpayable","type":"function"}]`))
	if err != nil {
		return "", err
	}

	data, err := erc20ABI.Pack("transfer", to, amount)
	if err != nil {
		return "", err
	}

	fromAddr := gethcrypto.PubkeyToAddress(fromPriv.PublicKey)

	nonce, err := h.Client.PendingNonceAt(ctx, fromAddr)
	if err != nil {
		return "", err
	}
	gasPrice, err := h.Client.SuggestGasPrice(ctx)
	if err != nil {
		return "", err
	}

	// 估算 gas
	msg := ethereum.CallMsg{From: fromAddr, To: &token, Data: data}
	gasLimit, err := h.Client.EstimateGas(ctx, msg)
	if err != nil || gasLimit < 60_000 {
		gasLimit = 120_000
	}

	chainID := h.ChainID
	if chainID == nil || chainID.Sign() <= 0 {
		chainID, _ = h.Client.ChainID(ctx)
	}

	tx := types.NewTx(&types.LegacyTx{
		Nonce:    nonce,
		To:       &token,
		Value:    big.NewInt(0),
		Gas:      gasLimit,
		GasPrice: gasPrice,
		Data:     data,
	})

	signed, err := types.SignTx(tx, types.NewEIP155Signer(chainID), fromPriv)
	if err != nil {
		return "", err
	}
	if err := h.Client.SendTransaction(ctx, signed); err != nil {
		return "", err
	}
	return signed.Hash().Hex(), nil
}

// -----------------------------
// 等交易 receipt 成功（仅判断 status）
// -----------------------------
func (h *FactoryHandler) waitTxSuccess(ctx context.Context, txHash common.Hash, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(1200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("context: %w", err)
		}
		if !time.Now().Before(deadline) {
			return errors.New("timeout waiting receipt")
		}
		receipt, err := h.Client.TransactionReceipt(ctx, txHash)
		if err == nil && receipt != nil {
			if receipt.Status == 1 {
				return nil
			}
			return fmt.Errorf("receipt status=%d", receipt.Status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// waitReceipt 轮询直到拿到 receipt 或超时 / context 取消
func (h *FactoryHandler) waitReceipt(ctx context.Context, txHash common.Hash, timeout time.Duration) (*types.Receipt, error) {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(1200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("等待回执中断: %w", err)
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("timeout waiting receipt (%v)", timeout)
		}
		receipt, err := h.Client.TransactionReceipt(ctx, txHash)
		if err == nil && receipt != nil {
			return receipt, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// -----------------------------
// 从 receipt 解析 bookAddr
//
// 说明：由于你当前 factory ABI 没有事件定义，这里采用“可配置 + 兜底启发式”的解析方式：
// - 推荐：在 .env 配置 BOOK_CREATED_EVENT_TOPIC0（0x...），与 factory 合约 emit 的事件 topic0 一致
// - 如果未配置：尝试从 logs 中找第一个 address==factory 的 log，取 Topics[1] 作为 bookAddr（需 indexed address）
// - 解析后会用 CodeAt 校验该地址确实是合约（code != 0x）
// -----------------------------
func (h *FactoryHandler) parseBookAddrFromReceipt(ctx context.Context, factory common.Address, receipt *types.Receipt) (common.Address, error) {
	// 1) 可选：按 topic0 精确匹配
	topic0Env := config.Global.BookCreatedEventTopic0 // 例如 0xabc...
	var wantTopic0 common.Hash
	hasTopic0 := false
	if topic0Env != "" {
		topic0Env = strings.TrimPrefix(strings.ToLower(topic0Env), "0x")
		if len(topic0Env) == 64 {
			b, err := hex.DecodeString(topic0Env)
			if err == nil && len(b) == 32 {
				copy(wantTopic0[:], b)
				hasTopic0 = true
			}
		}
	}

	// topic1 位置（默认 1，代表 Topics[1] 是 bookAddr）
	topicPos := 1
	if v := fmt.Sprintf("%v", config.Global.BookCreatedBookTopicPos); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 3 {
			topicPos = n
		}
	}

	// 2) 扫 logs 找候选地址
	var candidates []common.Address
	for _, lg := range receipt.Logs {
		if lg == nil {
			continue
		}
		if lg.Address != factory {
			continue
		}
		if len(lg.Topics) <= topicPos {
			continue
		}
		if hasTopic0 && lg.Topics[0] != wantTopic0 {
			continue
		}
		addr := common.BytesToAddress(lg.Topics[topicPos].Bytes())
		if addr == (common.Address{}) {
			continue
		}
		candidates = append(candidates, addr)
	}

	// 3) 兜底：如果没有任何候选且未配置 topic0，则尝试“第一个来自 factory 的 log”
	if len(candidates) == 0 && !hasTopic0 {
		for _, lg := range receipt.Logs {
			if lg == nil {
				continue
			}
			if lg.Address != factory {
				continue
			}
			if len(lg.Topics) >= 2 {
				addr := common.BytesToAddress(lg.Topics[1].Bytes())
				if addr != (common.Address{}) {
					candidates = append(candidates, addr)
					break
				}
			}
		}
	}

	if len(candidates) == 0 {
		return common.Address{}, errors.New("receipt logs 中未找到可解析的 bookAddr（建议在 factory 合约 emit BookCreated，并配置 BOOK_CREATED_EVENT_TOPIC0）")
	}

	// 4) 验证候选地址确实是合约（code != 0x）
	for _, c := range candidates {
		code, err := h.Client.CodeAt(ctx, c, nil)
		if err == nil && len(code) > 0 {
			return c, nil
		}
	}
	return common.Address{}, errors.New("找到了候选地址，但 CodeAt 校验都不是合约（code=0x）；请确认 factory 是否 emit 了包含 bookAddr 的事件并且 bookAddr 是 indexed")
}

// -----------------------------
// 写入 Redis：vault:book:meta:<bookAddr> 以及辅助索引（可选）
// -----------------------------
func (h *FactoryHandler) saveBookMeta(ctx context.Context, bookAddr common.Address, req DeployBookReq) error {
	bookKey := "vault:book:meta:" + strings.ToLower(bookAddr.Hex())
	now := time.Now().Unix()

	fields := map[string]interface{}{
		"publisher": strings.ToLower(strings.TrimSpace(req.Publisher)),
		"symbol":    strings.ToUpper(strings.TrimSpace(req.Symbol)),
		"serial":    strings.TrimSpace(req.Serial),
		"name":      strings.TrimSpace(req.Name),
		"author":    strings.TrimSpace(req.Author),
		"createdAt": now,
	}

	if err := h.RDB.HSet(ctx, bookKey, fields).Err(); err != nil {
		return err
	}

	// 可选：给 publisher 维护一个书列表，方便你后续排查/分页（不影响 idx:books）
	pub := strings.ToLower(strings.TrimSpace(req.Publisher))
	listKey := "vault:publisher:books:" + pub
	_ = h.RDB.ZAdd(ctx, listKey, redis.Z{Score: float64(now), Member: strings.ToLower(bookAddr.Hex())}).Err()

	// 可选：初始化 mint / sales 统计 key（后续你排查 mint nft 总数会用到）
	// 你可以在 mint handler 里 INCRBY 这些 key
	_ = h.RDB.SetNX(ctx, "vault:book:minted:"+strings.ToLower(bookAddr.Hex()), 0, 0).Err()
	_ = h.RDB.SetNX(ctx, "vault:book:sales:"+strings.ToLower(bookAddr.Hex()), 0, 0).Err()

	return nil
}

// deployBookRelayer 返回 deployBook 第 5 个参数（address）：RELAYER_ADDRESS 或 TREASURY_ADDRESS
func (h *FactoryHandler) deployBookRelayer() (common.Address, error) {
	for _, key := range []string{"RELAYER_ADDRESS", "TREASURY_ADDRESS"} {
		s := strings.TrimSpace(os.Getenv(key))
		s = strings.TrimPrefix(strings.ToLower(s), "0x")
		if s != "" && common.IsHexAddress("0x"+s) {
			return common.HexToAddress("0x" + s), nil
		}
	}
	return common.Address{}, errors.New("RELAYER_ADDRESS 或 TREASURY_ADDRESS 未设置")
}

// deployBookBaseURI 返回 deployBook 第 4 个参数（baseURI）：req.BaseURI 或 req.Serial 或 env BASE_URI
func (h *FactoryHandler) deployBookBaseURI(req DeployBookReq) string {
	if s := strings.TrimSpace(req.BaseURI); s != "" {
		return s
	}
	if s := strings.TrimSpace(req.Serial); s != "" {
		return s
	}
	return config.Global.BaseURI
}

// deployFeeWei 解析 FACTORY_DEPLOY_FEE_CFX（支持小数如 0.01），单位 wei (1 ether = 1e18)
func deployFeeWei() *big.Int {
	feeStr := config.Global.FactoryDeployFeeWei.String()
	if feeStr == "" {
		return big.NewInt(0)
	}
	f, err := strconv.ParseFloat(feeStr, 64)
	if err != nil || f <= 0 {
		return big.NewInt(0)
	}
	// 0.01 -> 0.01 * 1e18
	val := new(big.Float).SetFloat64(f)
	mult := new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	val.Mul(val, mult)
	wei := new(big.Int)
	val.Int(wei)
	return wei
}

// -----------------------------
// Factory deployBook 部署（backend 代付签名）deployBook(string,string,string,string,address,uint256)
// -----------------------------
func (h *FactoryHandler) deployByFactory(ctx context.Context, backendPriv *ecdsa.PrivateKey, factory common.Address, req DeployBookReq, publisher common.Address) (string, error) {
	relayerAddr, err := h.deployBookRelayer()
	if err != nil {
		return "", err
	}
	baseURI := h.deployBookBaseURI(req)

	factoryABI, err := abi.JSON(strings.NewReader(`[
		{"inputs":[
			{"name":"bookName","type":"string"},
			{"name":"symbol","type":"string"},
			{"name":"authorName","type":"string"},
			{"name":"baseURI","type":"string"},
			{"name":"relayer","type":"address"},
			{"name":"extra","type":"uint256"}
		],"name":"deployBook","outputs":[],"stateMutability":"payable","type":"function"}
	]`))
	if err != nil {
		return "", err
	}

	data, err := factoryABI.Pack("deployBook",
		strings.TrimSpace(req.Name),
		strings.TrimSpace(req.Symbol),
		strings.TrimSpace(req.Author),
		baseURI,
		relayerAddr,
		big.NewInt(0),
	)
	if err != nil {
		return "", err
	}

	fromAddr := gethcrypto.PubkeyToAddress(backendPriv.PublicKey)

	nonce, err := h.Client.PendingNonceAt(ctx, fromAddr)
	if err != nil {
		return "", err
	}

	value := deployFeeWei()

	// 预检：eth_call 模拟执行，若会 revert 则直接返回原因，避免发交易
	msg := ethereum.CallMsg{From: fromAddr, To: &factory, Value: value, Data: data}
	if _, err := h.Client.CallContract(ctx, msg, nil); err != nil {
		if revertData, ok := ethclient.RevertErrorData(err); ok && len(revertData) > 0 {
			if reason, unpackErr := abi.UnpackRevert(revertData); unpackErr == nil {
				return "", fmt.Errorf("部署预检失败（合约将 revert）: %s", reason)
			}
		}
		return "", fmt.Errorf("部署预检失败: %w", err)
	}

	// 估算 gas
	gasLimit, err := h.Client.EstimateGas(ctx, msg)
	if err != nil || gasLimit < 500_000 {
		gasLimit = 5_000_000
	}

	chainID := h.ChainID
	if chainID == nil || chainID.Sign() <= 0 {
		chainID, _ = h.Client.ChainID(ctx)
	}

	// 优先 EIP-1559；若节点/链不支持 tip cap 再回退 Legacy。
	var tx *types.Transaction
	tipCap, tipErr := h.Client.SuggestGasTipCap(ctx)
	if tipErr == nil && tipCap != nil && tipCap.Sign() > 0 {
		head, headErr := h.Client.HeaderByNumber(ctx, nil)
		if headErr == nil && head != nil && head.BaseFee != nil && head.BaseFee.Sign() > 0 {
			feeCap := new(big.Int).Mul(head.BaseFee, big.NewInt(2))
			feeCap.Add(feeCap, tipCap)
			tx = types.NewTx(&types.DynamicFeeTx{
				ChainID:   chainID,
				Nonce:     nonce,
				To:        &factory,
				Value:     value,
				Gas:       gasLimit,
				GasTipCap: tipCap,
				GasFeeCap: feeCap,
				Data:      data,
			})
		}
	}
	if tx == nil {
		gasPrice, gpErr := h.Client.SuggestGasPrice(ctx)
		if gpErr != nil {
			return "", gpErr
		}
		gasPrice = applyGasPriceBump(gasPrice)
		tx = types.NewTx(&types.LegacyTx{
			Nonce:    nonce,
			To:       &factory,
			Value:    value,
			Gas:      gasLimit,
			GasPrice: gasPrice,
			Data:     data,
		})
	}

	signed, err := types.SignTx(tx, types.LatestSignerForChainID(chainID), backendPriv)
	if err != nil {
		return "", err
	}
	if err := h.Client.SendTransaction(ctx, signed); err != nil {
		return "", err
	}
	return signed.Hash().Hex(), nil
}

// getDeployBookRevertReason 在指定区块用 eth_call 重放 deployBook，解析 revert 原因（用于 status=0 时给用户提示）
func (h *FactoryHandler) getDeployBookRevertReason(ctx context.Context, factory common.Address, req DeployBookReq, fromAddr common.Address, blockNumber *big.Int) (string, error) {
	relayerAddr, err := h.deployBookRelayer()
	if err != nil {
		return "", err
	}
	baseURI := h.deployBookBaseURI(req)
	factoryABI, err := abi.JSON(strings.NewReader(`[
		{"inputs":[
			{"name":"bookName","type":"string"},
			{"name":"symbol","type":"string"},
			{"name":"authorName","type":"string"},
			{"name":"baseURI","type":"string"},
			{"name":"relayer","type":"address"},
			{"name":"extra","type":"uint256"}
		],"name":"deployBook","outputs":[],"stateMutability":"payable","type":"function"}
	]`))
	if err != nil {
		return "", err
	}
	data, err := factoryABI.Pack("deployBook",
		strings.TrimSpace(req.Name),
		strings.TrimSpace(req.Symbol),
		strings.TrimSpace(req.Author),
		baseURI,
		relayerAddr,
		big.NewInt(0),
	)
	if err != nil {
		return "", err
	}
	value := deployFeeWei()
	msg := ethereum.CallMsg{From: fromAddr, To: &factory, Value: value, Data: data}
	_, err = h.Client.CallContract(ctx, msg, blockNumber)
	if err == nil {
		return "", nil
	}
	revertData, ok := ethclient.RevertErrorData(err)
	if !ok || len(revertData) == 0 {
		return "", err
	}
	return abi.UnpackRevert(revertData)
}

// PrecheckCode 预检查激活码（兼容旧逻辑）
func (h *FactoryHandler) PrecheckCode(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		h.sendJSON(w, 400, map[string]interface{}{"ok": false, "error": "缺少激活码"})
		return
	}

	codeKey := "vault:codes:" + code
	exists, err := h.RDB.Exists(r.Context(), codeKey).Result()
	if err != nil {
		h.sendJSON(w, 500, map[string]interface{}{"ok": false, "error": "Redis 错误: " + err.Error()})
		return
	}
	if exists == 0 {
		h.sendJSON(w, 404, map[string]interface{}{"ok": false, "valid": false})
		return
	}

	codeData, _ := h.RDB.HGetAll(r.Context(), codeKey).Result()
	h.sendJSON(w, 200, map[string]interface{}{
		"ok":    true,
		"valid": true,
		"used":  codeData["used"] == "true",
		"role":  codeData["role"],
	})
}

// VerifyPublisher 验证出版社身份：输入 codeHash，返回绑定地址
func (h *FactoryHandler) VerifyPublisher(w http.ResponseWriter, r *http.Request) {
	codeHash := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("codeHash")))
	codeHash = strings.TrimPrefix(codeHash, "0x")
	if codeHash == "" {
		h.sendJSON(w, 400, map[string]interface{}{"ok": false, "error": "缺少 codeHash"})
		return
	}

	data, err := h.RDB.HGetAll(r.Context(), "vault:bind:"+codeHash).Result()
	if err != nil || len(data) == 0 {
		h.sendJSON(w, 404, map[string]interface{}{"ok": false, "error": "未找到出版社信息"})
		return
	}

	if strings.ToLower(data["role"]) != "publisher" {
		h.sendJSON(w, 403, map[string]interface{}{"ok": false, "error": "非出版社角色"})
		return
	}

	h.sendJSON(w, 200, map[string]interface{}{
		"ok":      true,
		"address": data["address"],
	})
}

// GetPublisherBalance 查询出版社余额：输入 codeHash，返回绑定地址原生代币余额；symbol 由 ChainID 决定（如 PAS/CFX/ETH）
func (h *FactoryHandler) GetPublisherBalance(w http.ResponseWriter, r *http.Request) {
	codeHash := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("codeHash")))
	codeHash = strings.TrimPrefix(codeHash, "0x")
	if codeHash == "" {
		h.sendJSON(w, 400, map[string]interface{}{"ok": false, "error": "缺少 codeHash"})
		return
	}

	data, err := h.RDB.HGetAll(r.Context(), "vault:bind:"+codeHash).Result()
	if err != nil || len(data) == 0 {
		h.sendJSON(w, 404, map[string]interface{}{"ok": false, "error": "未找到出版社信息"})
		return
	}

	address := strings.TrimSpace(data["address"])
	if !common.IsHexAddress(address) {
		h.sendJSON(w, 500, map[string]interface{}{"ok": false, "error": "绑定地址格式不正确"})
		return
	}

	balance, err := h.Client.BalanceAt(r.Context(), common.HexToAddress(address), nil)
	if err != nil {
		h.sendJSON(w, 500, map[string]interface{}{"ok": false, "error": "查询余额失败: " + err.Error()})
		return
	}

	// 18 位小数，单位由链决定
	balanceHuman := new(big.Float).Quo(new(big.Float).SetInt(balance), big.NewFloat(1e18))
	h.sendJSON(w, 200, map[string]interface{}{
		"ok":      true,
		"address": address,
		"balance": balanceHuman.Text('f', 6),
		"symbol":  NativeTokenSymbol(h.ChainID),
	})
}
