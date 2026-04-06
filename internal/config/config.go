package config

import (
	"log"
	"math/big"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// AppConfig 保存整个后端用到的所有环境变量配置
type AppConfig struct {
	// 基础网络
	Port    string
	RPCURL  string
	ChainID *big.Int

	// Redis
	RedisAddr string

	// 合约地址 & 逻辑开关
	FactoryAddr             string
	ContractAddr            string // 兼容旧版单一合约模式
	BookContract            string // 兼容旧版单一合约模式
	BookAddress             string // 兼容旧版单一合约模式
	AllowContractFallback   bool   // 是否在 factory 模式下允许 fallback 到单一合约
	NFTStatsContract        string
	EndGameAddr             string

	// Gas & Deploy
	FactoryDeployFeeWei         *big.Int
	GasPriceMultiplier          float64
	MinGasPriceWei              *big.Int
	DeployReceiptWaitSec        int
	DeployBookHandlerExtraSec   int
	BookCreatedEventTopic0      string
	BookCreatedBookTopicPos     int

	// Mint & Keys
	RelayerPrivateKey           string
	ExtraRelayerKeys            []string // 提取出来的统一 Relayer 密钥
	BackendPrivateKey           string
	PreflightCall               bool
	SecondaryActivateReceiver   string
	TreasuryAddress             string

	// 其他辅助
	BaseURI          string
	QRCodeBaseURL    string
	CastBin          string
	DebugCast        bool

	// 统计轮询
	NFTStatsFromBlock uint64
	NFTStatsInterval  time.Duration
	NFTStatsChunk     uint64
	NFTStatsPoll      time.Duration

	// 充值 & 地理库
	USDTContract     string
	USDTAdminPrivKey string
	AdminAPIKey      string
	GeoLiteCityMMDB  string
	QQWRYDat         string
}

// Global 供不方便注入的地方使用（尽量少用）
var Global *AppConfig

func getEnv(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	valStr := getEnv(key, "")
	if valStr == "" {
		return fallback
	}
	val, err := strconv.Atoi(valStr)
	if err != nil {
		return fallback
	}
	return val
}

func getEnvBool(key string, fallback bool) bool {
	valStr := strings.ToLower(getEnv(key, ""))
	if valStr == "1" || valStr == "true" || valStr == "yes" {
		return true
	}
	if valStr == "0" || valStr == "false" || valStr == "no" {
		return false
	}
	return fallback
}

// Load 读取并解析环境变量
func Load(dotenvPath string) (*AppConfig, error) {
	if err := godotenv.Load(dotenvPath); err != nil {
		log.Println("⚠️ 未加载 .env:", err)
	} else {
		log.Println("✅ 已加载 .env:", dotenvPath)
	}

	cfg := &AppConfig{}

	cfg.Port = getEnv("PORT", "8080")
	cfg.RPCURL = getEnv("RPC_URL", "http://localhost:8545")
	
	cidStr := getEnv("CHAIN_ID", "1337")
	cfg.ChainID, _ = new(big.Int).SetString(cidStr, 10)

	cfg.RedisAddr = getEnv("REDIS_ADDR", "localhost:6379")

	cfg.FactoryAddr = strings.ToLower(getEnv("FACTORY_ADDR", ""))
	cfg.ContractAddr = strings.ToLower(getEnv("CONTRACT_ADDR", ""))
	cfg.BookContract = strings.ToLower(getEnv("BOOK_CONTRACT", ""))
	cfg.BookAddress = strings.ToLower(getEnv("BOOK_ADDRESS", ""))
	cfg.AllowContractFallback = getEnvBool("ALLOW_CONTRACT_FALLBACK", false)

	cfg.NFTStatsContract = strings.ToLower(getEnv("NFT_STATS_CONTRACT", ""))
	cfg.EndGameAddr = strings.ToLower(getEnv("ENDGAME_ADDR", ""))

	// 解析 factory deploy fee (CFX -> Wei)
	feeStr := getEnv("FACTORY_DEPLOY_FEE_CFX", "0")
	cfg.FactoryDeployFeeWei = big.NewInt(0)
	if f, err := strconv.ParseFloat(feeStr, 64); err == nil && f > 0 {
		weiFloat := new(big.Float).Mul(big.NewFloat(f), big.NewFloat(1e18))
		weiFloat.Int(cfg.FactoryDeployFeeWei)
	}

	// Gas
	multiplierStr := getEnv("GAS_PRICE_MULTIPLIER", "1.1")
	if m, err := strconv.ParseFloat(multiplierStr, 64); err == nil && m > 0 {
		cfg.GasPriceMultiplier = m
	} else {
		cfg.GasPriceMultiplier = 1.1
	}

	minGasStr := getEnv("MIN_GAS_PRICE_WEI", "")
	cfg.MinGasPriceWei = big.NewInt(0)
	if minGasStr != "" {
		cfg.MinGasPriceWei, _ = new(big.Int).SetString(minGasStr, 10)
	}

	cfg.DeployReceiptWaitSec = getEnvInt("DEPLOY_RECEIPT_WAIT_SEC", 120)
	cfg.DeployBookHandlerExtraSec = getEnvInt("DEPLOY_BOOK_HANDLER_EXTRA_SEC", 30)

	cfg.BookCreatedEventTopic0 = getEnv("BOOK_CREATED_EVENT_TOPIC0", "0xf855d198d21f81f50721e3d793d65d1ae11c52cf4d29b0cf2adb8308192e45b2")
	cfg.BookCreatedBookTopicPos = getEnvInt("BOOK_CREATED_BOOK_TOPIC_POS", 1) // default topic 1

	// Keys
	// 尝试解析 relayer key
	rKey := getEnv("PRIVATE_KEY_0", "")
	if rKey == "" { rKey = getEnv("RELAYER_PRIVATE_KEY", "") }
	if rKey == "" { rKey = getEnv("PUBLISHER_OWNER_PRIVKEY", "") }
	if rKey == "" { rKey = getEnv("PRIVATE_KEY", "") }
	cfg.RelayerPrivateKey = strings.TrimPrefix(rKey, "0x")

	for i := 1; i < 10; i++ {
		pk := strings.TrimSpace(os.Getenv("PRIVATE_KEY_" + strconv.Itoa(i)))
		if pk != "" {
			cfg.ExtraRelayerKeys = append(cfg.ExtraRelayerKeys, strings.TrimPrefix(pk, "0x"))
		}
	}


	cfg.BackendPrivateKey = strings.TrimPrefix(getEnv("BACKEND_PRIVATE_KEY", ""), "0x")
	
	cfg.PreflightCall = getEnvBool("PREFLIGHT_CALL", true)
	cfg.TreasuryAddress = strings.ToLower(getEnv("TREASURY_ADDRESS", ""))
	cfg.SecondaryActivateReceiver = strings.ToLower(getEnv("SECONDARY_ACTIVATE_RECEIVER", cfg.TreasuryAddress))

	cfg.QRCodeBaseURL = getEnv("QRCODE_BASE_URL", "")
	cfg.BaseURI = getEnv("BASE_URI", "")
	cfg.CastBin = getEnv("CAST_BIN", "cast")
	cfg.DebugCast = getEnvBool("DEBUG_CAST", false)

	cfg.NFTStatsFromBlock = uint64(getEnvInt("NFT_STATS_FROM_BLOCK", 0))
	cfg.NFTStatsInterval = time.Duration(getEnvInt("NFT_STATS_INTERVAL", 10))
	cfg.NFTStatsChunk = uint64(getEnvInt("NFT_STATS_CHUNK", 1000))
	cfg.NFTStatsPoll = time.Duration(getEnvInt("NFT_STATS_POLL", 30))

	cfg.USDTContract = strings.ToLower(getEnv("USDT_CONTRACT", ""))
	cfg.USDTAdminPrivKey = getEnv("USDT_ADMIN_PRIVKEY", "")
	cfg.AdminAPIKey = getEnv("ADMIN_API_KEY", "")

	cfg.GeoLiteCityMMDB = getEnv("GEOLITE2_CITY_MMDB", "/opt/Whale-Vault/geoip/GeoLite2-City.mmdb")
	cfg.QQWRYDat = getEnv("QQWRY_DAT", "qqwry.dat")

	Global = cfg
	return cfg, nil
}
