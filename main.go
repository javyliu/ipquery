package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/oschwald/maxminddb-golang"
	"github.com/pg9182/ip2x"
)

var (
	apiKey   *string
	resolver *geoResolver
)

var localization = struct {
	Countries map[string]string `json:"countries"`
	Regions   map[string]string `json:"regions"`
	Cities    map[string]string `json:"cities"`
}{}

// loadMap 从给定的本地化 JSON 文件路径加载映射表。
func loadMap(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Printf("警告: 无法加载本地化文件 %s: %v。使用空映射。", path, err)
		return
	}
	if err := json.Unmarshal(data, &localization); err != nil {
		log.Printf("警告: 解析本地化文件 %s 失败: %v。使用空映射。", path, err)
	}
}

// mmdbLocaleFromPath 从本地化文件名推导 MMDB names 使用的语言标签，
// 例如 "./zh-CN.json" -> "zh-CN"。
func mmdbLocaleFromPath(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// localizationKeyReplacer 将第三方来源常见的弯引号归一化为 ASCII 引号，
// 使 "Tai’an" 等名称能匹配 zh-CN.json 中以 "'" 为键的条目。
var localizationKeyReplacer = strings.NewReplacer(
	"\u2018", "'", // ‘
	"\u2019", "'", // ’
	"\u02bc", "'", // ʼ
	"\u2032", "'", // ′
	"\u201c", "\"", // “
	"\u201d", "\"", // ”
)

func localize(field, value string) string {
	var table map[string]string
	switch field {
	case "country_name":
		table = localization.Countries
	case "region_name":
		table = localization.Regions
	case "city_name":
		table = localization.Cities
	default:
		return value
	}
	if v, ok := table[value]; ok {
		return v
	}
	if v, ok := table[localizationKeyReplacer.Replace(value)]; ok {
		return v
	}
	return value
}

type QueryResult struct {
	IP          string `json:"ip"`
	Country     string `json:"country"`
	CountryCode string `json:"country_code"`
	Region      string `json:"province"`
	City        string `json:"city"`
	Code        string `json:"code"`

	// 交叉验证字段
	Verified      bool     `json:"verified"`
	Confidence    string   `json:"confidence"`
	Source        string   `json:"source"`
	Discrepancies []string `json:"discrepancies,omitempty"`

	Error string `json:"error,omitempty"`
}

func md5sign(str string) string {
	sum := md5.Sum([]byte(str))
	return hex.EncodeToString(sum[:])
}

func writeJSONError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func queryIP(ip string) QueryResult {
	ip = strings.TrimSpace(ip)
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return QueryResult{IP: ip, Error: "无效的 IP 地址"}
	}

	gr := resolver.resolve(addr)
	if gr.Source == "" {
		return QueryResult{IP: ip, Error: "查询失败: 两个数据源均无结果"}
	}

	return QueryResult{
		IP:            ip,
		Country:       gr.Location.Country,
		CountryCode:   gr.Location.CountryCode,
		Region:        gr.Location.Region,
		City:          gr.Location.City,
		Code:          "0",
		Verified:      gr.Verified,
		Confidence:    gr.Confidence,
		Source:        gr.Source,
		Discrepancies: gr.Discrepancies,
	}
}

func queryHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	params := r.URL.Query()
	ipParam := params.Get("ip")
	if ipParam == "" {
		writeJSONError(w, "缺少必要参数：IP", http.StatusBadRequest)
		return
	}

	if *apiKey != "" {
		timeStamp := params.Get("time")
		sign := params.Get("sign")
		if timeStamp == "" || sign == "" {
			writeJSONError(w, "缺少必要参数：时间戳和签名", http.StatusBadRequest)
			return
		}
		needSign := md5sign(ipParam + timeStamp + *apiKey)
		if sign != needSign {
			writeJSONError(w, "签名不正确", http.StatusBadRequest)
			return
		}
	}
	log.Println(r.URL)

	ips := strings.Split(ipParam, ",")
	results := make([]QueryResult, 0, len(ips))
	for _, ip := range ips {
		results = append(results, queryIP(ip))
	}

	if len(results) == 1 {
		result := results[0]
		if result.Error != "" {
			writeJSONError(w, "查询失败", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(result)
		return
	}
	_ = json.NewEncoder(w).Encode(results)
}

func getStringOrEmpty(r ip2x.Record, field ip2x.DBField) string {
	val, _ := r.GetString(field)
	return val
}

func runQueryMode(ips []string) {
	results := make([]QueryResult, 0, len(ips))
	for _, ip := range ips {
		results = append(results, queryIP(ip))
	}
	if data, err := json.MarshalIndent(results, "", "  "); err == nil {
		fmt.Println(string(data))
	} else {
		log.Fatalf("错误: 编码 JSON 失败: %v", err)
	}
}

func main() {
	query := flag.String("query", "", "直接查询 IP 地址（以逗号分隔）")
	dbPath := flag.String("db_path", "./IP2LOCATION-LITE-DB11.BIN", "IP2Location BIN 数据库路径，留空则禁用该数据源")
	mmdbPath := flag.String("mmdb_path", "./dbip-city-lite.mmdb", "DB-IP City Lite MMDB 数据库路径，留空则禁用该数据源")
	primary := flag.String("primary", sourceDBIP, "主数据源：dbip 或 ip2location（主源无结果时自动回退）")
	verifyRemote := flag.Bool("verify_remote", true, "国家或省份不一致时是否调用 ipwho.is 在线核验")
	whoisCache := flag.String("whois_cache", defaultWhoisCachePath, "ipwho.is 核验结果 SQLite 缓存路径，留空禁用缓存")
	whoisTimeout := flag.Duration("whois_timeout", defaultWhoisTimeout, "ipwho.is 单次请求超时时间（如 3s、500ms）")
	listenAddr := flag.String("port", ":8080", "API 监听地址")
	apiKey = flag.String("api_key", os.Getenv("IPQUERY_API_KEY"), "API Key")
	locale := flag.String("locale", "./zh-CN.json", "本地化 JSON 文件路径")
	flag.Parse()

	if *primary != sourceDBIP && *primary != sourceIP2Location {
		log.Fatalf("错误: 无效的 -primary 值 %q，仅支持 dbip 或 ip2location", *primary)
	}
	if *dbPath == "" && *mmdbPath == "" {
		log.Fatal("错误: 至少需要配置一个数据源（-db_path 或 -mmdb_path）")
	}
	if *whoisTimeout <= 0 {
		log.Fatal("错误: -whois_timeout 必须大于 0")
	}

	loadMap(*locale)

	resolver = &geoResolver{
		primary: *primary,
		locale:  mmdbLocaleFromPath(*locale),
		cache:   loadVerificationCache(*whoisCache),
	}
	defer resolver.cache.close()
	if *verifyRemote {
		resolver.verifier = newWhoisVerifier(*whoisTimeout)
	}

	if *dbPath != "" {
		f, err := os.Open(*dbPath)
		if err != nil {
			log.Fatalf("错误: 无法打开 IP2Location 数据库文件 %s: %v", *dbPath, err)
		}
		defer f.Close()

		ip2DB, err := ip2x.New(f)
		if err != nil {
			log.Fatalf("错误: 无法初始化 IP2Location 数据库 %s: %v", *dbPath, err)
		}
		resolver.ip2DB = ip2DB
		log.Printf("已加载 IP2Location 数据库: %s (IPv6=%v)", *dbPath, ip2DB.HasIPv6())
	}

	if *mmdbPath != "" {
		mm, err := maxminddb.Open(*mmdbPath)
		if err != nil {
			log.Fatalf("错误: 无法打开 DB-IP 数据库文件 %s: %v", *mmdbPath, err)
		}
		defer mm.Close()
		resolver.mmdb = mm
		log.Printf("已加载 DB-IP 数据库: %s (%s)", *mmdbPath, mm.Metadata.DatabaseType)
	}

	if *verifyRemote {
		if *whoisCache == "" {
			log.Println("已启用 ipwho.is 在线核验（未启用持久化缓存）")
		} else {
			log.Printf("已启用 ipwho.is 在线核验，SQLite 缓存: %s", *whoisCache)
		}
	}

	if *query != "" {
		runQueryMode(strings.Split(*query, ","))
		return
	}

	http.HandleFunc("/query", queryHandler)
	log.Printf("API 服务启动在 %s，访问 /query?ip=<IP地址>", *listenAddr)
	if err := http.ListenAndServe(*listenAddr, nil); err != nil {
		log.Fatalf("错误: 无法启动服务: %v", err)
	}
}
