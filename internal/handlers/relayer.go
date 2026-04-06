package handlers

import (
	"context"
	"crypto/ecdsa"
	"log"
	"math/big"
	"strings"
	"sync"
	"time"
	"whale-vault/relay/internal/config"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

// =============================================================================
// Relayer 钱包池
// 原在 auth.go，与身份验证逻辑无关，单独放在这里。
// =============================================================================

// Relayer 表示一个代付钱包
type Relayer struct {
	PrivateKey string
	Address    string
	Nonce      uint64
	Mu         sync.Mutex
}

var (
	Relayers []*Relayer
	relayIdx int
	relayMu  sync.Mutex
)

// NativeTokenSymbol 根据 ChainID 返回原生代币符号（用于日志展示）
func NativeTokenSymbol(chainID *big.Int) string {
	if chainID == nil {
		return "ETH"
	}
	switch chainID.Uint64() {
	case 1:
		return "ETH"
	case 5, 11155111:
		return "ETH" // Goerli, Sepolia
	case 43113, 43114:
		return "AVAX" // Avalanche Fuji / Mainnet
	case 71, 1030:
		return "CFX" // Conflux eSpace testnet / mainnet
	case 420420417:
		return "PAS"
	default:
		return "ETH"
	}
}

// LoadRelayers 从环境变量加载 Relayer 钱包池（在 main.go 启动时调用一次）
func LoadRelayers(client *ethclient.Client, chainID *big.Int) {
	log.Println("⛽ 开始加载 Relayer 钱包池...")
	Relayers = []*Relayer{}

	keys := []string{config.Global.RelayerPrivateKey}
	keys = append(keys, config.Global.ExtraRelayerKeys...)

	for i, privKey := range keys {
		if privKey == "" {
			if i == 0 {
				log.Println("⚠️  警告：未找到主 Relayer 私钥")
			}
			continue
		}

		privKey = strings.TrimPrefix(strings.TrimSpace(privKey), "0x")

		if len(privKey) != 64 || !isHexLowerOrUpper(privKey) {
			log.Printf("⚠️  私钥格式错误 (PRIVATE_KEY_%d): 应为64位hex，实际=%d", i, len(privKey))
			continue
		}

		privateKey, err := crypto.HexToECDSA(privKey)
		if err != nil {
			log.Printf("❌ 私钥解析失败 (PRIVATE_KEY_%d): %v", i, err)
			continue
		}

		publicKeyECDSA, ok := privateKey.Public().(*ecdsa.PublicKey)
		if !ok {
			log.Printf("❌ 无法获取公钥 (PRIVATE_KEY_%d)", i)
			continue
		}

		address := crypto.PubkeyToAddress(*publicKeyECDSA).Hex()

		var currentNonce uint64
		if client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			nonce, err := client.PendingNonceAt(ctx, common.HexToAddress(address))
			cancel()
			if err != nil {
				log.Printf("⚠️  无法获取 %s 的nonce: %v", address, err)
			} else {
				currentNonce = nonce
			}
		}

		Relayers = append(Relayers, &Relayer{
			PrivateKey: "0x" + privKey,
			Address:    strings.ToLower(address),
			Nonce:      currentNonce,
		})
		log.Printf("✅ 已加载 Relayer #%d: %s (Nonce: %d)", i, address, currentNonce)

		if client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			balance, err := client.BalanceAt(ctx, common.HexToAddress(address), nil)
			cancel()
			if err == nil {
				balanceHuman := new(big.Float).Quo(new(big.Float).SetInt(balance), big.NewFloat(1e18))
				log.Printf("   💰 余额: %s %s", balanceHuman.Text('f', 6), NativeTokenSymbol(chainID))
				if balance.Cmp(big.NewInt(1e18)) < 0 {
					log.Printf("   ⚠️  警告：余额较低，可能无法支付多次Gas费用")
				}
			}
		}
	}

	if len(Relayers) == 0 {
		log.Fatal("❌ 未配置任何Relayer钱包，请设置 PRIVATE_KEY_0 或 PRIVATE_KEY")
	}
	log.Printf("✅ Relayer 钱包池初始化完成，共 %d 个钱包", len(Relayers))
	log.Printf("🔗 当前网络 ChainID: %s", chainID.String())
}

// GetNextRelayer 轮询获取下一个可用 Relayer
func GetNextRelayer() *Relayer {
	relayMu.Lock()
	defer relayMu.Unlock()
	if len(Relayers) == 0 {
		log.Println("❌ 错误：Relayer池为空")
		return nil
	}
	r := Relayers[relayIdx%len(Relayers)]
	relayIdx++
	return r
}

// GetRelayerByAddress 根据地址查找 Relayer
func GetRelayerByAddress(address string) *Relayer {
	relayMu.Lock()
	defer relayMu.Unlock()
	searchAddr := strings.ToLower(strings.TrimSpace(address))
	for _, r := range Relayers {
		if strings.ToLower(r.Address) == searchAddr {
			return r
		}
	}
	return nil
}

// UpdateRelayerNonce 更新指定 Relayer 的 Nonce
func UpdateRelayerNonce(address string, newNonce uint64) {
	relayMu.Lock()
	defer relayMu.Unlock()
	searchAddr := strings.ToLower(strings.TrimSpace(address))
	for _, r := range Relayers {
		if strings.ToLower(r.Address) == searchAddr {
			r.Nonce = newNonce
			log.Printf("📝 更新 Relayer %s 的 Nonce: %d", address, newNonce)
			return
		}
	}
}
