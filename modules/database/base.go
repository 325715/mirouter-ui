package database

import (
	"io"
	"strconv"

	"encoding/json"
	"fmt"

	"github.com/shirou/gopsutil/v3/cpu"

	// "math"
	"net/http"
	"time"

	"github.com/Mirouterui/mirouter-ui/modules/config"

	"github.com/glebarez/sqlite"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// For database
type RouterHistory struct {
	gorm.Model
	Ip        string
	RouterNum int
	Cpu       int
	Cpu_tp    int
	Mem       int
	UpSpeed   int
	DownSpeed int
	UpTotal   int
	DownTotal int
	DeviceNum int
}
type DevicesHistory struct {
	gorm.Model
	Mac       string
	UpSpeed   int
	DownSpeed int
	UpTotal   int
	DownTotal int
}
type DeviceInfo struct {
	DevName          string `json:"devname"`
	DownloadTotal    int    `json:"download,string"`
	DownSpeed        int    `json:"downspeed,string"`
	Mac              string `json:"mac"`
	MaxDownloadSpeed int    `json:"maxdownloadspeed,string"`
	MaxUploadSpeed   int    `json:"maxuploadspeed,string"`
	Online           int    `json:"online,string"`
	UploadTotal      int    `json:"upload,string"`
	UpSpeed          int    `json:"upspeed,string"`
}

type Dev struct {
	Password string `json:"password"`
	Key      string `json:"key"`
	IP       string `json:"ip"`
}

func closeDB(db *gorm.DB) {
	if db == nil {
		return
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return
	}
	_ = sqlDB.Close()
}

// CheckDatabase checks the SQLite database file at the given path.
func CheckDatabase(databasePath string) {
	db, err := gorm.Open(sqlite.Open(databasePath), &gorm.Config{})
	if err != nil {
		logrus.Errorf("打开数据库失败 (%s): %v", databasePath, err)
		return
	}
	defer closeDB(db)

	if err = db.AutoMigrate(&RouterHistory{}); err != nil {
		logrus.Errorf("迁移 RouterHistory 表失败: %v", err)
	}
	if err = db.AutoMigrate(&DevicesHistory{}); err != nil {
		logrus.Errorf("迁移 DevicesHistory 表失败: %v", err)
	}
}

// StatusFetcher 用于拉取指定路由器的 /misystem/status 数据
type StatusFetcher func(routernum int) (map[string]interface{}, error)

// Savetodb saves device statistics to the database safely without panicking on offline routers or unexpected JSON fields.
func Savetodb(databasePath string, dev []config.Dev, tokens map[int]string, maxsaved int, fetcher ...StatusFetcher) {
	db, err := gorm.Open(sqlite.Open(databasePath), &gorm.Config{})
	if err != nil {
		logrus.Errorf("历史采样打开数据库失败: %v", err)
		return
	}
	defer closeDB(db)

	var fetchFn StatusFetcher
	if len(fetcher) > 0 && fetcher[0] != nil {
		fetchFn = fetcher[0]
	}

	for i, d := range dev {
		ip := d.IP
		routerNum := i

		var (
			result map[string]interface{}
			reqErr error
		)
		if fetchFn != nil {
			result, reqErr = fetchFn(i)
		} else {
			var tok string
			if tokens != nil {
				tok = tokens[i]
			}
			result, reqErr = fetchRouterStatusHTTP(ip, tok)
		}
		if reqErr != nil || result == nil {
			logrus.Warnf("历史采样跳过离线或异常路由器 #%d (%s): %v", routerNum, ip, reqErr)
			continue
		}

		cpuLoad, cpuTp, memUsage, upSpeed, downSpeed, upTotal, downTotal, deviceNum, devs, ok := parseRouterStats(result)
		if !ok {
			logrus.Warnf("路由器 #%d (%s) 返回的状态结构不完整，跳过本次采样入库", routerNum, ip)
			continue
		}

		var count int64
		db.Model(&RouterHistory{}).Where("router_num = ?", routerNum).Count(&count)
		if maxsaved > 0 && count >= int64(maxsaved) {
			logrus.Debug("删除历史数据")
			db.Exec("DELETE FROM router_histories WHERE router_num = ? AND created_at = (SELECT MIN(created_at) FROM router_histories WHERE router_num = ? );", routerNum, routerNum)
		}
		db.Create(&RouterHistory{
			Ip:        ip,
			RouterNum: routerNum,
			Cpu:       cpuLoad,
			Cpu_tp:    cpuTp,
			Mem:       memUsage,
			UpSpeed:   upSpeed,
			DownSpeed: downSpeed,
			UpTotal:   upTotal,
			DownTotal: downTotal,
			DeviceNum: deviceNum,
		})

		for _, devItem := range devs {
			devMap, isMap := devItem.(map[string]interface{})
			if !isMap || devMap == nil {
				continue
			}

			macVal, _ := devMap["mac"].(string)
			if macVal == "" {
				continue
			}

			data, err := json.Marshal(devMap)
			if err != nil {
				logrus.Debugf("序列化设备数据失败: %v", err)
				continue
			}

			var info DeviceInfo
			if err = json.Unmarshal(data, &info); err != nil {
				// 兼容部分固件将速率/流量返回为数字而非字符串的场景
				info = parseDeviceInfoFallback(devMap, macVal)
			}
			if info.Mac == "" {
				continue
			}

			db.Create(&DevicesHistory{
				Mac:       info.Mac,
				UpSpeed:   info.UpSpeed,
				DownSpeed: info.DownSpeed,
				UpTotal:   info.UploadTotal,
				DownTotal: info.DownloadTotal,
			})
			db.Model(&DevicesHistory{}).Where("mac = ?", info.Mac).Count(&count)
			if maxsaved > 0 && count >= int64(maxsaved) {
				logrus.Debug("删除历史数据")
				db.Exec("DELETE FROM devices_histories WHERE mac = ? AND created_at = (SELECT MIN(created_at) FROM devices_histories WHERE mac = ? );", info.Mac, info.Mac)
			}
		}
	}
}

func GetRouterHistory(databasePath string, routernum int, fixupfloat bool) []RouterHistory {
	history := []RouterHistory{}
	db, err := gorm.Open(sqlite.Open(databasePath), &gorm.Config{})
	if err != nil {
		logrus.Errorf("查询路由器历史打开数据库失败: %v", err)
		return history
	}
	defer closeDB(db)

	db.Where("router_num = ?", routernum).Find(&history)
	return history
}

func GetDeviceHistory(databasePath string, deviceMac string, fixupfloat bool) []DevicesHistory {
	history := []DevicesHistory{}
	db, err := gorm.Open(sqlite.Open(databasePath), &gorm.Config{})
	if err != nil {
		logrus.Errorf("查询设备历史打开数据库失败: %v", err)
		return history
	}
	defer closeDB(db)

	db.Where("mac = ?", deviceMac).Find(&history)
	return history
}

func fetchRouterStatusHTTP(ip string, token string) (map[string]interface{}, error) {
	if token == "" {
		return nil, fmt.Errorf("empty token")
	}
	url := fmt.Sprintf("http://%s/cgi-bin/luci/;stok=%s/api/misystem/status", ip, token)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil || result == nil {
		return nil, fmt.Errorf("invalid status JSON: %w", err)
	}
	if code, ok := toFloat64(result["code"]); !ok || int(code) != 0 {
		return nil, fmt.Errorf("router api returned non-zero code: %v", result["code"])
	}
	return result, nil
}

func toFloat64(v interface{}) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case int:
		return float64(val), true
	case int64:
		return float64(val), true
	case string:
		f, err := strconv.ParseFloat(val, 64)
		if err == nil {
			return f, true
		}
	}
	return 0, false
}

func parseDeviceInfoFallback(devMap map[string]interface{}, mac string) DeviceInfo {
	upSpd, _ := toFloat64(devMap["upspeed"])
	downSpd, _ := toFloat64(devMap["downspeed"])
	upTot, _ := toFloat64(devMap["upload"])
	downTot, _ := toFloat64(devMap["download"])
	return DeviceInfo{
		Mac:           mac,
		UpSpeed:       int(upSpd),
		DownSpeed:     int(downSpd),
		UploadTotal:   int(upTot),
		DownloadTotal: int(downTot),
	}
}

func parseRouterStats(result map[string]interface{}) (int, int, int, int, int, int, int, int, []interface{}, bool) {
	if result == nil {
		return 0, 0, 0, 0, 0, 0, 0, 0, nil, false
	}
	wanMap, okWan := result["wan"].(map[string]interface{})
	cpuMap, okCpu := result["cpu"].(map[string]interface{})
	memMap, okMem := result["mem"].(map[string]interface{})
	if !okWan || !okCpu || !okMem {
		return 0, 0, 0, 0, 0, 0, 0, 0, nil, false
	}

	upspeedTemp, _ := toFloat64(wanMap["upspeed"])
	downspeedTemp, _ := toFloat64(wanMap["downspeed"])
	uploadtotalTemp, _ := toFloat64(wanMap["upload"])
	downloadtotalTemp, _ := toFloat64(wanMap["download"])

	cpuLoadVal, _ := toFloat64(cpuMap["load"])
	memUsageVal, _ := toFloat64(memMap["usage"])
	cpuTpVal, _ := toFloat64(result["temperature"])

	var devicenumNow int
	if countMap, ok := result["count"].(map[string]interface{}); ok {
		onlineVal, _ := toFloat64(countMap["online"])
		devicenumNow = int(onlineVal)
	}

	devs, _ := result["dev"].([]interface{})

	return int(cpuLoadVal * 100), int(cpuTpVal), int(memUsageVal * 100),
		int(upspeedTemp), int(downspeedTemp), int(uploadtotalTemp), int(downloadtotalTemp),
		devicenumNow, devs, true
}

// func roundToOneDecimal(num int) int {
// 	return math.Round(num*100) / 100
// }

func checkErr(err error) {
	if err != nil {
		logrus.Debug(err)
	}
}
func GetCpuPercent() float64 {
	percent, err := cpu.Percent(time.Second, false)
	if err != nil || len(percent) == 0 {
		return 0
	}
	return percent[0] / 100
}

// func round(val int, roundOn int, places int) (newVal int) {
// 	var rounder int
// 	pow := math.Pow(10, int(places))
// 	intermed := val * pow
// 	_, frac := math.Modf(intermed)

// 	if frac >= roundOn {
// 		rounder = math.Ceil(intermed)
// 	} else {
// 		rounder = math.Floor(intermed)
// 	}
// 	newVal = rounder / pow
// 	return
// }
