package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	_ "flag"
	"fmt"
	"io"
	"net/http"
	"path/filepath"

	"github.com/Mirouterui/mirouter-ui/modules/config"
	"github.com/Mirouterui/mirouter-ui/modules/database"
	login "github.com/Mirouterui/mirouter-ui/modules/login"
	"github.com/Mirouterui/mirouter-ui/modules/tp"

	// _ "net/http/pprof"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/robfig/cron/v3"
	"github.com/shirou/gopsutil/cpu"
	"github.com/sirupsen/logrus"
)

var (
	tokens         map[int]string
	debug          bool
	port           int
	routerNames    map[int]string
	hardwares      map[int]string
	isLocals       map[int]bool
	tiny           bool
	dev            []config.Dev
	workdirectory  string
	Version        string
	databasepath   string
	flushTokenTime int
	maxsaved       int
	historyEnable  bool
	sampletime     int
	safemode       bool
	api_key        string
	address        string
	skipCheck      bool
)

const (
	authRejectBackoff     = 10 * time.Minute
	manualRefreshCooldown = 30 * time.Second
)

var (
	stateMutex        sync.RWMutex
	reconnectMuMap    sync.Mutex
	reconnectMutexes  map[int]*sync.Mutex
	lastReconnectMu   sync.Mutex
	lastReconnectTime map[int]time.Time
	authBackoffUntil  map[int]time.Time
	manualRefreshMu   sync.Mutex
	lastManualRefresh time.Time
	routerHTTPClient  = &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     90 * time.Second,
		},
	}
)

type Config struct {
	Dev          []config.Dev `json:"dev"`
	Debug        bool         `json:"debug"`
	Port         int          `json:"port"`
	Tiny         bool         `json:"tiny"`
	Databasepath string       `json:"databasepath"`
	Address      string       `json:"address"`
}

func init() {
	// 加载配置
	cfg, err := config.LoadConfig()
	if err != nil {
		logrus.Fatal(err)
	}

	dev = cfg.Dev
	debug = cfg.Debug
	port = cfg.Port
	tiny = cfg.Tiny
	maxsaved = cfg.History.MaxDeleted
	historyEnable = cfg.History.Enable
	sampletime = cfg.History.Sampletime
	flushTokenTime = cfg.FlushTokenTime
	workdirectory = cfg.Workdirectory
	databasepath = cfg.Databasepath
	safemode = cfg.SafeMode
	api_key = cfg.ApiKey
	tokens = make(map[int]string)
	routerNames = make(map[int]string)
	hardwares = make(map[int]string)
	isLocals = make(map[int]bool)
	reconnectMutexes = make(map[int]*sync.Mutex)
	lastReconnectTime = make(map[int]time.Time)
	authBackoffUntil = make(map[int]time.Time)
	address = cfg.Address
	skipCheck = cfg.SkipCheck
	// go func() {
	// 	logrus.Println(http.ListenAndServe(":6060", nil))
	// }()
}
func GetCpuPercent() float64 {
	percent, err := cpu.Percent(time.Second, false)
	if err != nil || len(percent) == 0 {
		return 0
	}
	return percent[0] / 100
}

func getRouterReconnectMutex(routernum int) *sync.Mutex {
	reconnectMuMap.Lock()
	defer reconnectMuMap.Unlock()
	mu, ok := reconnectMutexes[routernum]
	if !ok {
		mu = &sync.Mutex{}
		reconnectMutexes[routernum] = mu
	}
	return mu
}

func isValidRouterNum(routernum int) bool {
	return routernum >= 0 && routernum < len(dev)
}

func getRouterToken(routernum int) string {
	stateMutex.RLock()
	defer stateMutex.RUnlock()
	return tokens[routernum]
}

func getRouterName(routernum int) string {
	stateMutex.RLock()
	defer stateMutex.RUnlock()
	return routerNames[routernum]
}

func getRouterHardware(routernum int) string {
	stateMutex.RLock()
	defer stateMutex.RUnlock()
	return hardwares[routernum]
}

func isRouterLocal(routernum int) bool {
	stateMutex.RLock()
	defer stateMutex.RUnlock()
	return isLocals[routernum]
}

func extractAPICode(result map[string]interface{}) (int, bool) {
	if result == nil {
		return -1, false
	}
	switch v := result["code"].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	}
	return -1, false
}

// verifyAPIKey 强制要求配置了非空 api_key 且请求参数严格匹配，杜绝空串恒等绕过
func verifyAPIKey(c *gin.Context) bool {
	if strings.TrimSpace(api_key) == "" {
		c.JSON(http.StatusForbidden, gin.H{"msg": "api_key is empty in config.yaml; sensitive endpoint disabled"})
		return false
	}
	if c.Query("api_key") != api_key {
		c.JSON(http.StatusUnauthorized, gin.H{"msg": "Authentication failed"})
		return false
	}
	return true
}

// resolveStaticDir 优先使用当前目录预置的 static/，否则落入持久化 workdirectory/static（如 /app/data/static）
func resolveStaticDir() string {
	if _, err := os.Stat("static/index.html"); err == nil {
		return "static"
	}
	if strings.TrimSpace(workdirectory) != "" {
		return filepath.Join(workdirectory, "static")
	}
	return "static"
}

func getconfig(c *gin.Context) {
	type DevNoPassword struct {
		Key     string `json:"key"`
		IP      string `json:"ip"`
		IsLocal bool   `json:"is_local"`
	}
	type History struct {
		Enable       bool   `json:"enable"`
		MaxDeleted   int    `json:"maxsaved"`
		Databasepath string `json:"databasepath"`
		Sampletime   int    `json:"sampletime"`
	}
	devsNoPassword := []DevNoPassword{}
	for _, d := range dev {
		devNoPassword := DevNoPassword{
			Key:     d.Key,
			IP:      d.IP,
			IsLocal: d.IsLocal,
		}
		devsNoPassword = append(devsNoPassword, devNoPassword)
	}
	history := History{}
	history.Enable = historyEnable
	history.MaxDeleted = maxsaved
	history.Databasepath = databasepath
	history.Sampletime = sampletime
	c.JSON(http.StatusOK, map[string]interface{}{
		"tiny":           tiny,
		"port":           port,
		"debug":          debug,
		"dev":            devsNoPassword,
		"history":        history,
		"flushTokenTime": flushTokenTime,
		"ver":            Version,
	})
}

func refreshSingleToken(index int, d config.Dev) error {
	lastReconnectMu.Lock()
	until := authBackoffUntil[index]
	lastReconnectMu.Unlock()
	if now := time.Now(); now.Before(until) {
		return fmt.Errorf("路由器 #%d (%s) 处于认证失败冷却期（剩余 %s），请检查 config.yaml 密码配置", index, d.IP, until.Sub(now).Round(time.Second))
	}

	token, routerName, hardware, err := login.GetToken(d.Password, d.Key, d.IP, skipCheck)
	if err != nil {
		if errors.Is(err, login.ErrAuthRejected) {
			lastReconnectMu.Lock()
			authBackoffUntil[index] = time.Now().Add(authRejectBackoff)
			lastReconnectMu.Unlock()
			logrus.Errorf("路由器 #%d (%s) 认证被拒绝，已暂停该路由器自动登录 %s 以防触发路由器封禁，请检查 config.yaml 密码配置", index, d.IP, authRejectBackoff)
		}
		stateMutex.Lock()
		tokens[index] = ""
		stateMutex.Unlock()
		return err
	}

	lastReconnectMu.Lock()
	delete(authBackoffUntil, index)
	lastReconnectMu.Unlock()

	stateMutex.Lock()
	defer stateMutex.Unlock()
	tokens[index] = token
	routerNames[index] = routerName
	hardwares[index] = hardware
	isLocals[index] = d.IsLocal
	logrus.Debug(hardware)
	return nil
}

func gettoken(dev []config.Dev) error {
	var firstErr error
	for i, d := range dev {
		if err := refreshSingleToken(i, d); err != nil {
			logrus.Warnf("获取路由器 %s 登录令牌失败（等待断网重连中）: %v", d.IP, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
	}
	return firstErr
}

func handleRouterAPI(routernum int, apipath string) (map[string]interface{}, error) {
	if !isValidRouterNum(routernum) {
		return nil, fmt.Errorf("router index out of range: %d", routernum)
	}
	if strings.Contains(apipath, "..") {
		return nil, fmt.Errorf("invalid api path: %s", apipath)
	}
	cleanPath := strings.TrimPrefix(apipath, "/")
	ip := dev[routernum].IP
	tok := getRouterToken(routernum)
	url := fmt.Sprintf("http://%s/cgi-bin/luci/;stok=%s/api/%s", ip, tok, cleanPath)

	// 1. 复用全局 Keep-Alive HTTP 连接池，并保留严格的 5 秒超时保护
	resp, err := routerHTTPClient.Get(url)

	var result map[string]interface{}
	code := -1
	hasCode := false
	httpStatus := 0

	if err == nil {
		httpStatus = resp.StatusCode
		defer resp.Body.Close()
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			err = fmt.Errorf("read router response failed: %w", readErr)
		} else if unmarshalErr := json.Unmarshal(body, &result); unmarshalErr != nil || result == nil {
			err = fmt.Errorf("invalid JSON from router (HTTP %d): %w", resp.StatusCode, unmarshalErr)
		} else {
			code, hasCode = extractAPICode(result)
			if !hasCode {
				if resp.StatusCode == http.StatusOK && len(result) > 0 {
					// 兼容部分小米 LuCI 接口（如 /xqsystem/fac_info）返回合法非空 JSON 但不含 code 字段
					code = 0
					hasCode = true
				} else {
					err = fmt.Errorf("router response missing 'code' field (HTTP %d)", resp.StatusCode)
				}
			}
		}
	}

	authExpired := tok == "" || code == 1101 || code == 401 || code == 1501 ||
		httpStatus == http.StatusUnauthorized || httpStatus == http.StatusForbidden

	// 2. 检测到网络故障（err != nil）、令牌为空或会话失效（HTTP 401/403 或 code 1101/401/1501）时，触发静默自愈
	if err != nil || authExpired {
		// 按单台路由器独立加锁 + 15 秒重连冷却保护，彻底避免某台离线路由器阻塞其他在线路由器的重连
		rMu := getRouterReconnectMutex(routernum)
		rMu.Lock()
		now := time.Now()
		shouldRetry := false
		lastReconnectMu.Lock()
		expired := now.Sub(lastReconnectTime[routernum]) > 15*time.Second
		if expired {
			lastReconnectTime[routernum] = now
		}
		lastReconnectMu.Unlock()

		if expired {
			logrus.Warnf("检测到路由器 %s 连接断开或令牌失效 (http:%d, code:%d, err:%v)，正在静默尝试登录重连并获取新 stok...", ip, httpStatus, code, err)

			// 仅重连当前故障路由器，避免被其他离线路由器拖慢
			if loginErr := refreshSingleToken(routernum, dev[routernum]); loginErr == nil {
				logrus.Infof("路由器 %s 静默登录重连成功！已同步最新 Token", ip)
				shouldRetry = true
			} else {
				logrus.Warnf("路由器 %s 静默登录重连尝试失败（依然离线中）: %v", ip, loginErr)
			}
		}
		rMu.Unlock()

		// 只要本次重连成功，或其他并发协程刚刚刷新出了新的有效 Token，立即无感二次重发
		newTok := getRouterToken(routernum)
		if shouldRetry || (newTok != "" && newTok != tok) {
			retryUrl := fmt.Sprintf("http://%s/cgi-bin/luci/;stok=%s/api/%s", ip, newTok, cleanPath)
			retryResp, retryErr := routerHTTPClient.Get(retryUrl)
			if retryErr == nil {
				defer retryResp.Body.Close()
				retryBody, readErr := io.ReadAll(retryResp.Body)
				var retryResult map[string]interface{}
				if readErr == nil && json.Unmarshal(retryBody, &retryResult) == nil && retryResult != nil {
					retryCode, ok := extractAPICode(retryResult)
					if !ok && retryResp.StatusCode == http.StatusOK && len(retryResult) > 0 {
						retryCode, ok = 0, true
					}
					if ok && retryCode == 0 {
						logrus.Info("自动无感重试并获取数据成功！")
						if isRouterLocal(routernum) && cleanPath == "misystem/status" {
							cpuPercent := GetCpuPercent()
							if cpuMap, ok := retryResult["cpu"].(map[string]interface{}); ok {
								cpuMap["load"] = cpuPercent
							}
						}
						return retryResult, nil
					}
				}
			}
		}

		// 如果是因为网络连接或非 JSON 响应本身报错，直接返回错误
		if err != nil {
			return nil, fmt.Errorf("xiaomi router offline or connection error: %w", err)
		}
	}

	// 正常返回请求结果
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("xiaomi router api response failed with code: %d", code)
	}

	if isRouterLocal(routernum) && cleanPath == "misystem/status" {
		cpuPercent := GetCpuPercent()
		if cpuMap, ok := result["cpu"].(map[string]interface{}); ok {
			cpuMap["load"] = cpuPercent
		}
	}
	return result, nil
}

func main() {
	// starttime := int(time.Now().Unix())
	logrus.Info("Current backend version: " + Version)

	if !debug {
		gin.SetMode(gin.ReleaseMode)
	}

	r := gin.New()
	r.Use(gin.Recovery())

	c := cron.New(cron.WithChain(
		cron.Recover(cron.DefaultLogger),
		cron.SkipIfStillRunning(cron.DefaultLogger),
	))

	// 添加 CORS 中间件
	r.Use(func(c *gin.Context) {
		c.Writer.Header().Set("Access-Control-Allow-Origin", "*")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}
		c.Next()
	})

	staticDir := resolveStaticDir()
	if !tiny {
		indexFile := filepath.Join(staticDir, "index.html")
		if _, err := os.Stat(indexFile); os.IsNotExist(err) {
			logrus.Infof("未检测到 %s，开始从 https://file.zhya.top/mi-ui-static.zip 自动下载最新静态资源包...", indexFile)
			if err := downloadAndUnzip("https://file.zhya.top/mi-ui-static.zip", staticDir); err != nil {
				logrus.Errorf("下载并解压静态资源包失败（后端 API 将继续运行，稍后可手动放入 %s）: %v", staticDir, err)
				_ = os.MkdirAll(staticDir, 0755)
			} else {
				logrus.Infof("静态资源包下载并解压至 %s 成功！", staticDir)
			}
		} else {
			logrus.Infof("已加载持久化前端静态目录: %s", staticDir)
		}

		// 使用物理磁盘目录进行极速挂载
		r.StaticFS("/web/", http.Dir(staticDir))

		// 重定向到 /web/
		r.GET("/", func(c *gin.Context) {
			c.Redirect(http.StatusMovedPermanently, "/web/")
		})
	}

	r.GET("/routerapi/:routernum/api/*apipath", func(c *gin.Context) {
		routernum, err := strconv.Atoi(c.Param("routernum"))
		if err != nil || !isValidRouterNum(routernum) {
			c.JSON(http.StatusBadRequest, gin.H{"msg": "Parameter error"})
			return
		}
		apipath := c.Param("apipath")
		if strings.Contains(apipath, "..") {
			c.JSON(http.StatusBadRequest, gin.H{"msg": "Invalid API path"})
			return
		}
		logrus.Debug(apipath)

		switch apipath {
		case "/xqsystem/router_name":
			c.JSON(http.StatusOK, gin.H{"routerName": getRouterName(routernum)})
			return

		case
			"/misystem/status",
			"/misystem/devicelist",
			"/xqsystem/internet_connect",
			"/xqsystem/fac_info",
			"/misystem/messages",
			"/xqsystem/upnp",
			"/xqnetwork/diagdevicelist",
			"/xqsystem/get_location":
			result, err := handleRouterAPI(routernum, apipath)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"msg": err.Error()})
				return
			}
			c.JSON(http.StatusOK, result)
			return

		default:
			if !safemode {
				if !verifyAPIKey(c) {
					return
				}
				result, err := handleRouterAPI(routernum, apipath)
				if err != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"msg": err.Error()})
					return
				}
				c.JSON(http.StatusOK, result)
				return
			}
			c.JSON(http.StatusForbidden, gin.H{"msg": "This API needs authentication (safemode is enabled)."})
			return
		}
	})

	r.GET("/routerapi/:routernum/systemapi/gettemperature", func(c *gin.Context) {
		routernum, err := strconv.Atoi(c.Param("routernum"))
		if err != nil || !isValidRouterNum(routernum) {
			c.JSON(http.StatusBadRequest, gin.H{"msg": "Parameter error"})
			return
		}
		result := tp.GetTemperature(c, routernum, getRouterHardware(routernum), dev)
		if result.Success {
			c.JSON(http.StatusOK, gin.H{
				"data":   result.Data,
				"status": result.Status,
			})
			return
		}
		c.JSON(http.StatusNotImplemented, gin.H{"msg": "This device is not supported"})
	})

	// r.GET("/api/v1/data", func(c *gin.Context) {
	// 	chart := c.Query("chart")
	// 	dimensions := c.Query("dimensions")

	// 	ip := dev[netdata_routernum].IP
	// 	token := tokens[netdata_routernum]
	// 	cpuLoad, memAvailable, _, _, upSpeed, downSpeed, temperature, deviceOnline, _, _ := netdata.ProcessData(ip, token)

	// 	switch chart {
	// 	case "system.cpu":
	// 		if onrouters[netdata_routernum] {
	// 			cpuLoad = int(GetCpuPercent() * 100)
	// 		}
	// 		data := netdata.GenerateArray("system.cpu", cpuLoad, starttime, "system.cpu", "system.cpu")
	// 		c.JSON(http.StatusOK, data)
	// 		return
	// 	case "mem.available":
	// 		data := netdata.GenerateArray("mem.available", memAvailable, starttime, "avail", "MemAvailable")
	// 		c.JSON(http.StatusOK, data)
	// 		return
	// 	case "device.online":
	// 		data := netdata.GenerateArray("device.online", deviceOnline, starttime, "online", "online")
	// 		c.JSON(http.StatusOK, data)
	// 		return
	// 	case "net.eth0":
	// 		if dimensions == "received" {
	// 			data := netdata.GenerateArray("net.eth0", downSpeed, starttime, "received", "received")
	// 			c.JSON(http.StatusOK, data)
	// 			return
	// 		}
	// 		if dimensions == "sent" {
	// 			data := netdata.GenerateArray("net.eth0", -upSpeed, starttime, "sent", "sent")
	// 			c.JSON(http.StatusOK, data)
	// 			return
	// 		}
	// 		c.String(http.StatusOK, "缺失参数")
	// 		return
	// 	case "sensors.temp_thermal_zone0_thermal_thermal_zone0":
	// 		data := netdata.GenerateArray("sensors.temp_thermal_zone0_thermal_thermal_zone0", temperature, starttime, "temperature", "temperature")
	// 		c.JSON(http.StatusOK, data)
	// 		return
	// 	default:
	// 		c.JSON(http.StatusOK, map[string]interface{}{
	// 			"code": 1102,
	// 			"msg":  "该图表数据不支持",
	// 		})
	// 		return
	// 	}
	// })

	r.GET("/systemapi/getconfig", getconfig)

	r.GET("/systemapi/getrouterhistory", func(c *gin.Context) {
		routernum, err := strconv.Atoi(c.Query("routernum"))
		fixupfloat := c.Query("fixupfloat")
		if fixupfloat == "" {
			fixupfloat = "false"
		}
		fixupfloat_bool, err1 := strconv.ParseBool(fixupfloat)
		if err != nil || err1 != nil || !isValidRouterNum(routernum) {
			c.JSON(http.StatusBadRequest, gin.H{"msg": "Parameter error"})
			return
		}
		if !historyEnable {
			c.JSON(http.StatusServiceUnavailable, gin.H{"msg": "History data is not enabled"})
			return
		}
		history := database.GetRouterHistory(databasepath, routernum, fixupfloat_bool)

		c.JSON(http.StatusOK, gin.H{"history": history})
	})

	r.GET("/systemapi/getdevicehistory", func(c *gin.Context) {
		deviceMac := c.Query("devicemac")
		fixupfloat := c.Query("fixupfloat")
		if fixupfloat == "" {
			fixupfloat = "false"
		}
		fixupfloat_bool, err := strconv.ParseBool(fixupfloat)

		if deviceMac == "" || len(deviceMac) != 17 || err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"msg": "Parameter error"})
			return
		}
		if !historyEnable {
			c.JSON(http.StatusServiceUnavailable, gin.H{"msg": "History data is not enabled"})
			return
		}
		history := database.GetDeviceHistory(databasepath, deviceMac, fixupfloat_bool)

		c.JSON(http.StatusOK, gin.H{"history": history})
	})

	// 永久路由器历史流量汇总与按时/天/月/年聚合查询接口（不受 maxsaved 滚动清理影响）
	r.GET("/systemapi/getlongtermtraffic", func(c *gin.Context) {
		rStr := c.DefaultQuery("routernum", "0")
		routernum, err := strconv.Atoi(rStr)
		if err != nil || !isValidRouterNum(routernum) {
			c.JSON(http.StatusBadRequest, gin.H{"msg": "Parameter error"})
			return
		}
		if !historyEnable {
			c.JSON(http.StatusServiceUnavailable, gin.H{"msg": "History data is not enabled"})
			return
		}
		granularity := c.DefaultQuery("granularity", "day")
		rangeKey := c.DefaultQuery("range", "30d")
		result := database.GetLongTermRouterTraffic(databasepath, routernum, granularity, rangeKey)
		c.JSON(http.StatusOK, result)
	})

	// 永久终端设备流量排行榜（含离线历史设备）与单设备长期按日/按月流量序列接口
	r.GET("/systemapi/getdevicetrafficstats", func(c *gin.Context) {
		if !historyEnable {
			c.JSON(http.StatusServiceUnavailable, gin.H{"msg": "History data is not enabled"})
			return
		}
		deviceMac := strings.TrimSpace(c.Query("devicemac"))
		if deviceMac != "" {
			if len(deviceMac) != 17 {
				c.JSON(http.StatusBadRequest, gin.H{"msg": "Parameter error"})
				return
			}
			routerNumFilter := -1
			if rStr := strings.TrimSpace(c.Query("routernum")); rStr != "" {
				parsed, err := strconv.Atoi(rStr)
				if err != nil || !isValidRouterNum(parsed) {
					c.JSON(http.StatusBadRequest, gin.H{"msg": "Parameter error"})
					return
				}
				routerNumFilter = parsed
			}
			granularity := c.DefaultQuery("granularity", "day")
			series := database.GetSingleDeviceLongTermTraffic(databasepath, deviceMac, granularity, routerNumFilter)
			c.JSON(http.StatusOK, gin.H{"series": series})
			return
		}

		rStr := c.DefaultQuery("routernum", "0")
		routernum, err := strconv.Atoi(rStr)
		if err != nil || !isValidRouterNum(routernum) {
			c.JSON(http.StatusBadRequest, gin.H{"msg": "Parameter error"})
			return
		}
		rangeKey := c.DefaultQuery("range", "month")
		devices := database.GetDeviceTrafficLeaderboard(databasepath, routernum, rangeKey)
		c.JSON(http.StatusOK, gin.H{"devices": devices})
	})

	r.GET("/systemapi/flushstatic", func(c *gin.Context) {
		if !verifyAPIKey(c) {
			return
		}
		logrus.Infof("收到手动刷新静态资源请求，开始重新下载解压至 %s...", staticDir)
		err := downloadAndUnzip("https://file.zhya.top/mi-ui-static.zip", staticDir)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"msg": "Flush static failed: " + err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"msg": "Static resources flushed successfully"})
	})

	shutdownCh := make(chan struct{})
	var shutdownOnce sync.Once
	triggerShutdown := func() {
		shutdownOnce.Do(func() {
			close(shutdownCh)
		})
	}

	r.GET("/systemapi/refresh", func(c *gin.Context) {
		manualRefreshMu.Lock()
		now := time.Now()
		if elapsed := now.Sub(lastManualRefresh); elapsed < manualRefreshCooldown {
			remaining := (manualRefreshCooldown - elapsed).Round(time.Second)
			manualRefreshMu.Unlock()
			c.JSON(http.StatusTooManyRequests, gin.H{"msg": fmt.Sprintf("Refresh too frequent, please retry in %s", remaining)})
			return
		}
		lastManualRefresh = now
		manualRefreshMu.Unlock()

		err := gettoken(dev)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"msg": "Refresh token failed: " + err.Error()})
			return
		}
		logrus.Debugln("Execution completed")
		c.JSON(http.StatusOK, gin.H{"msg": "Execution completed"})
	})

	r.GET("/systemapi/quit", func(c *gin.Context) {
		if !verifyAPIKey(c) {
			return
		}
		c.JSON(http.StatusOK, gin.H{"msg": "Shutting down"})
		go func() {
			time.Sleep(200 * time.Millisecond)
			triggerShutdown()
		}()
	})

	// 启动时并发尝试登录各路由器：单台离线绝不阻塞 Web 服务启动，在线路由器立即可用
	// 离线路由器将由后台重试与定时刷新任务静默自愈重连
	var startupWG sync.WaitGroup
	onlineCount := 0
	var onlineMu sync.Mutex
	for i, d := range dev {
		startupWG.Add(1)
		go func(idx int, item config.Dev) {
			defer startupWG.Done()
			if err := refreshSingleToken(idx, item); err != nil {
				logrus.Warnf("启动时获取路由器 #%d (%s) 令牌失败（不阻塞服务启动，后台将自动重连）: %v", idx, item.IP, err)
				return
			}
			onlineMu.Lock()
			onlineCount++
			onlineMu.Unlock()
		}(i, d)
	}
	startupWG.Wait()
	logrus.Infof("启动初始握手完成：%d/%d 台路由器在线，Web 服务立即启动！", onlineCount, len(dev))

	database.CheckDatabase(databasepath)
	c.AddFunc("@every "+strconv.Itoa(flushTokenTime)+"s", func() { gettoken(dev) })

	if historyEnable {
		c.AddFunc("@every "+strconv.Itoa(sampletime)+"s", func() {
			database.Savetodb(databasepath, dev, nil, maxsaved, func(routernum int) (map[string]interface{}, error) {
				return handleRouterAPI(routernum, "/misystem/status")
			})
		})
	}
	c.Start()

	srv := &http.Server{
		Addr:    fmt.Sprintf("%s:%d", address, port),
		Handler: r,
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-quit
		triggerShutdown()
	}()

	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logrus.Fatalf("HTTP server listen failed: %v", err)
		}
	}()

	<-shutdownCh
	logrus.Info("Server is shutting down...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logrus.Errorf("HTTP server graceful shutdown error: %v", err)
	}

	// Stop scheduled tasks and wait for in-flight jobs to finish before closing SQLite
	cronCtx := c.Stop()
	<-cronCtx.Done()
	database.CloseDatabase()

	logrus.Info("Server closed")
}

// downloadAndUnzip 从指定的 URL 下载 Zip 资源并解压到目标目录
func downloadAndUnzip(url string, destDir string) error {
	// 1. 创建目标临时文件，用于存储下载的 zip
	tmpFile, err := os.CreateTemp("", "mi-ui-static-*.zip")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	defer os.Remove(tmpFile.Name())
	defer tmpFile.Close()

	// 2. 发起 HTTP GET 请求下载
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("请求下载地址失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载请求返回非 200 状态码: %d", resp.StatusCode)
	}

	// 3. 写入临时文件
	_, err = io.Copy(tmpFile, resp.Body)
	if err != nil {
		return fmt.Errorf("写入临时文件失败: %w", err)
	}

	// 4. 重置临时文件指针到开头
	_, err = tmpFile.Seek(0, 0)
	if err != nil {
		return fmt.Errorf("重置文件指针失败: %w", err)
	}

	// 5. 获取临时文件大小
	stat, err := tmpFile.Stat()
	if err != nil {
		return fmt.Errorf("获取临时文件状态失败: %w", err)
	}

	// 6. 用 archive/zip 读取并解开到 destDir
	zipReader, err := zip.NewReader(tmpFile, stat.Size())
	if err != nil {
		return fmt.Errorf("读取 zip 文件失败: %w", err)
	}

	// 确保目标目录存在
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("创建目标目录失败: %w", err)
	}

	for _, f := range zipReader.File {
		// 统一处理 Windows 压缩包中的反斜杠 \，替换为标准正斜杠 /
		cleanedName := strings.ReplaceAll(f.Name, "\\", "/")
		
		// 拼接解压后的物理完整路径
		fpath := filepath.Join(destDir, cleanedName)

		// 严格检查路径安全（防止同前缀目录绕过 Zip Slip 防护）
		cleanDest := filepath.Clean(destDir)
		cleanPath := filepath.Clean(fpath)
		if cleanPath != cleanDest && !strings.HasPrefix(cleanPath, cleanDest+string(os.PathSeparator)) {
			continue
		}

		if f.FileInfo().IsDir() {
			os.MkdirAll(fpath, 0755)
			continue
		}

		// 创建该文件所在的父级目录
		if err := os.MkdirAll(filepath.Dir(fpath), 0755); err != nil {
			return fmt.Errorf("创建文件父目录失败: %w", err)
		}

		// 写入物理文件
		outFile, err := os.OpenFile(fpath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, f.Mode())
		if err != nil {
			return fmt.Errorf("创建输出文件失败: %w", err)
		}

		rc, err := f.Open()
		if err != nil {
			outFile.Close()
			return fmt.Errorf("打开 zip 内文件流失败: %w", err)
		}

		_, err = io.Copy(outFile, rc)
		rc.Close()
		outFile.Close()
		if err != nil {
			return fmt.Errorf("解压写入文件失败: %w", err)
		}
	}

	return nil
}
