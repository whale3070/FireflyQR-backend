package handlers

import (
	"context"
	"net"
	"strings"

	"github.com/oschwald/geoip2-golang"
)

// =============================================================================
// analytics.go - 分析相关的类型、常量和 GeoIP 工具函数
// GetDistribution / GetLeaderboard / CaptureEcho 是 RelayHandler 的方法，已移至 relay.go
// =============================================================================

// analyticsCtx 异步写 Redis 用（不能用 r.Context()，请求结束后会被取消）
var analyticsCtx = context.Background()

// geoIPGlobal 包级 GeoIP reader，main.go 通过 SetGeoIP 注入
var geoIPGlobal *geoip2.Reader

// SetGeoIP 在 main.go 初始化时调用一次
func SetGeoIP(db *geoip2.Reader) { geoIPGlobal = db }

// MapNode ECharts 热力图节点：[lng, lat, count]
type MapNode struct {
	Name  string    `json:"name"`
	Value []float64 `json:"value"`
}

// LeaderboardItem 排行榜条目
type LeaderboardItem struct {
	Name  string  `json:"name"`
	Count int     `json:"count"`
	Lng   float64 `json:"lng"`
	Lat   float64 `json:"lat"`
}

// Redis key 常量
const (
	keyOldLocations = "vault:analytics:locations" // 旧格式兼容
	keyCoords       = "vault:heatmap:coords"      // field="city_NA" -> "lng,lat"
	keyCounts       = "vault:heatmap:counts"      // field="city_NA" -> count
	keyLocations    = "vault:heatmap:locations"   // 兼容输出："lng,lat,count"
)

// parseIP 解析 IP 字符串（支持带端口、带逗号的格式）
func parseIP(s string) net.IP {
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	if strings.Contains(s, ",") {
		s = strings.TrimSpace(strings.Split(s, ",")[0])
	}
	return net.ParseIP(strings.TrimSpace(s))
}

// pickCityName 从 GeoIP names map 中取最佳城市名（中文优先）
func pickCityName(names map[string]string) string {
	if names == nil {
		return ""
	}
	for _, lang := range []string{"zh-CN", "zh", "en"} {
		if v := strings.TrimSpace(names[lang]); v != "" {
			return v
		}
	}
	for _, v := range names {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// pickLocationDisplay 从 GeoIP City 记录取最佳展示名：城市→省份→国家→未知
func pickLocationDisplay(rec *geoip2.City) string {
	if rec == nil {
		return "未知"
	}
	if s := pickCityName(rec.City.Names); strings.TrimSpace(s) != "" {
		return s
	}
	if len(rec.Subdivisions) > 0 {
		if s := pickCityName(rec.Subdivisions[0].Names); strings.TrimSpace(s) != "" {
			return s
		}
	}
	if s := pickCityName(rec.Country.Names); strings.TrimSpace(s) != "" {
		return s
	}
	return "未知"
}
