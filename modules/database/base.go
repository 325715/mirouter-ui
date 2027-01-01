package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mirouterui/mirouter-ui/modules/config"
	"github.com/glebarez/sqlite"
	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// 默认采用东八区 (UTC+8) 切分日/月流量账本，兼容无 tzdata 的精简 Alpine 容器
var statZone = time.FixedZone("CST", 8*3600)

var (
	dbMu             sync.Mutex
	sharedDB         *gorm.DB
	sharedPath       string
	statusHTTPClient = &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        32,
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     90 * time.Second,
		},
	}
)

// High-resolution rolling history tables (bounded by maxsaved)
type RouterHistory struct {
	gorm.Model
	Ip        string
	RouterNum int `gorm:"index:idx_rh_router_num"`
	Cpu       int
	Cpu_tp    int
	Mem       int
	UpSpeed   int64
	DownSpeed int64
	UpTotal   int64
	DownTotal int64
	DeviceNum int
}

type DevicesHistory struct {
	gorm.Model
	Mac       string `gorm:"index:idx_dh_mac"`
	UpSpeed   int64
	DownSpeed int64
	UpTotal   int64
	DownTotal int64
}

// Permanent long-term traffic archive tables (NEVER deleted by maxsaved)
type RouterTrafficStat struct {
	ID           uint      `gorm:"primaryKey"`
	RouterNum    int       `gorm:"uniqueIndex:idx_rts_router_hour;index:idx_rts_router_date;index:idx_rts_router_month"`
	Ip           string    `gorm:"size:64"`
	StatHour     string    `gorm:"size:16;uniqueIndex:idx_rts_router_hour"` // YYYY-MM-DD HH:00
	StatDate     string    `gorm:"size:10;index:idx_rts_router_date"`       // YYYY-MM-DD
	StatMonth    string    `gorm:"size:7;index:idx_rts_router_month"`       // YYYY-MM
	StatYear     string    `gorm:"size:4;index"`                            // YYYY
	UpBytes      int64     `json:"up_bytes"`
	DownBytes    int64     `json:"down_bytes"`
	MaxUpSpeed   int64     `json:"max_up_speed"`
	MaxDownSpeed int64     `json:"max_down_speed"`
	SampleCount  int       `json:"sample_count"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type DeviceTrafficStat struct {
	ID           uint      `gorm:"primaryKey"`
	Mac          string    `gorm:"size:20;uniqueIndex:idx_dts_router_mac_date;index:idx_dts_date;index:idx_dts_month"`
	DevName      string    `gorm:"size:128"`
	RouterNum    int       `gorm:"uniqueIndex:idx_dts_router_mac_date;index"`
	StatDate     string    `gorm:"size:10;uniqueIndex:idx_dts_router_mac_date;index:idx_dts_date"` // YYYY-MM-DD
	StatMonth    string    `gorm:"size:7;index:idx_dts_month"`                                      // YYYY-MM
	StatYear     string    `gorm:"size:4;index"`                                                    // YYYY
	UpBytes      int64     `json:"up_bytes"`
	DownBytes    int64     `json:"down_bytes"`
	MaxUpSpeed   int64     `json:"max_up_speed"`
	MaxDownSpeed int64     `json:"max_down_speed"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type TrafficCheckpoint struct {
	TargetKey     string `gorm:"primaryKey;size:64"` // "router:0" or "dev:AA:BB:CC:DD:EE:FF"
	DevName       string `gorm:"size:128"`
	LastUpTotal   int64
	LastDownTotal int64
	UpdatedAt     time.Time
}

// API DTOs for Long-Term Traffic Queries
type TrafficSummaryOverview struct {
	TodayDown       int64  `json:"today_down"`
	TodayUp         int64  `json:"today_up"`
	MonthDown       int64  `json:"month_down"`
	MonthUp         int64  `json:"month_up"`
	YearDown        int64  `json:"year_down"`
	YearUp          int64  `json:"year_up"`
	TotalDown       int64  `json:"total_down"`
	TotalUp         int64  `json:"total_up"`
	FirstRecordDate string `json:"first_record_date"`
	TotalHoursSaved int64  `json:"total_hours_saved"`
}

type TrafficBucketPoint struct {
	Period       string `json:"period"`
	UpBytes      int64  `json:"up_bytes"`
	DownBytes    int64  `json:"down_bytes"`
	TotalBytes   int64  `json:"total_bytes"`
	MaxUpSpeed   int64  `json:"max_up_speed"`
	MaxDownSpeed int64  `json:"max_down_speed"`
}

type LongTermRouterTrafficResult struct {
	Summary TrafficSummaryOverview `json:"summary"`
	Series  []TrafficBucketPoint   `json:"series"`
}

type DeviceTrafficLeaderboardItem struct {
	Mac          string `json:"mac"`
	DevName      string `json:"dev_name"`
	UpBytes      int64  `json:"up_bytes"`
	DownBytes    int64  `json:"down_bytes"`
	TotalBytes   int64  `json:"total_bytes"`
	MaxUpSpeed   int64  `json:"max_up_speed"`
	MaxDownSpeed int64  `json:"max_down_speed"`
	LastActive   string `json:"last_active"`
}

type DeviceInfo struct {
	DevName          string `json:"devname"`
	DownloadTotal    int64  `json:"download,string"`
	DownSpeed        int64  `json:"downspeed,string"`
	Mac              string `json:"mac"`
	MaxDownloadSpeed int64  `json:"maxdownloadspeed,string"`
	MaxUploadSpeed   int64  `json:"maxuploadspeed,string"`
	Online           int64  `json:"online,string"`
	UploadTotal      int64  `json:"upload,string"`
	UpSpeed          int64  `json:"upspeed,string"`
}

// getDB 获取全局复用的 SQLite 单例连接（开启 WAL 模式 + 5000ms 锁等待 + 单连接串行化，彻底根除 database is locked）
func getDB(databasePath string) (*gorm.DB, error) {
	dbMu.Lock()
	defer dbMu.Unlock()

	if sharedDB != nil && sharedPath == databasePath {
		return sharedDB, nil
	}
	if sharedDB != nil {
		if oldSQL, err := sharedDB.DB(); err == nil && oldSQL != nil {
			_ = oldSQL.Close()
		}
		sharedDB = nil
	}

	db, err := gorm.Open(sqlite.Open(databasePath), &gorm.Config{})
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	// 单连接池 + WAL 模式：进程内所有并发协程通过 Go 连接池排队，绝不触发 SQLITE_BUSY
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)

	db.Exec("PRAGMA journal_mode=WAL;")
	db.Exec("PRAGMA synchronous=NORMAL;")
	db.Exec("PRAGMA busy_timeout=5000;")

	sharedDB = db
	sharedPath = databasePath
	return sharedDB, nil
}

// PingDatabase 检查 SQLite 数据库连接是否健康（供 /healthz 健康检查使用）
func PingDatabase(databasePath string) error {
	db, err := getDB(databasePath)
	if err != nil {
		return err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Ping()
}

// CloseDatabase 优雅关闭全局数据库连接并刷盘 WAL
func CloseDatabase() {
	dbMu.Lock()
	defer dbMu.Unlock()
	if sharedDB == nil {
		return
	}
	sharedDB.Exec("PRAGMA wal_checkpoint(TRUNCATE);")
	if sqlDB, err := sharedDB.DB(); err == nil && sqlDB != nil {
		_ = sqlDB.Close()
	}
	sharedDB = nil
	sharedPath = ""
}

func formatTimeBuckets(t time.Time) (hourStr, dateStr, monthStr, yearStr string) {
	lt := t.In(statZone)
	return lt.Format("2006-01-02 15:00"),
		lt.Format("2006-01-02"),
		lt.Format("2006-01"),
		lt.Format("2006")
}

// calcTrafficDelta 计算两次累计流量读数之间的真实增量，自动处理路由器重启归零
func calcTrafficDelta(prev, curr int64) int64 {
	if curr <= 0 {
		return 0
	}
	if curr >= prev {
		return curr - prev
	}
	// 计数器发生回退（如路由器重启或重连后从 0 重新计数），本次增量为重启后的新累计值
	return curr
}

// CheckDatabase 初始化所有表结构，并在首次升级时将现有滚动历史无损回填至永久流量账本
func CheckDatabase(databasePath string) {
	db, err := getDB(databasePath)
	if err != nil {
		logrus.Errorf("打开数据库失败 (%s): %v", databasePath, err)
		return
	}

	// 移除旧版不含 router_num 的唯一索引，避免多路由/Mesh 场景下同一设备同日冲突
	db.Exec("DROP INDEX IF EXISTS idx_dts_mac_date;")

	if err = db.AutoMigrate(
		&RouterHistory{},
		&DevicesHistory{},
		&RouterTrafficStat{},
		&DeviceTrafficStat{},
		&TrafficCheckpoint{},
	); err != nil {
		logrus.Errorf("迁移数据库表结构失败: %v", err)
		return
	}

	// 补充复合索引，加速滚动清理（LIMIT -1 OFFSET ?）与按年/按月/单设备聚合查询
	compositeIndexes := []string{
		"CREATE INDEX IF NOT EXISTS idx_rh_router_id ON router_histories (router_num, id);",
		"CREATE INDEX IF NOT EXISTS idx_dh_mac_id ON devices_histories (mac, id);",
		"CREATE INDEX IF NOT EXISTS idx_rts_router_year ON router_traffic_stats (router_num, stat_year);",
		"CREATE INDEX IF NOT EXISTS idx_dts_router_month ON device_traffic_stats (router_num, stat_month);",
		"CREATE INDEX IF NOT EXISTS idx_dts_router_year ON device_traffic_stats (router_num, stat_year);",
		"CREATE INDEX IF NOT EXISTS idx_dts_mac_router_date ON device_traffic_stats (mac, router_num, stat_date);",
	}
	for _, ddl := range compositeIndexes {
		if err := db.Exec(ddl).Error; err != nil {
			logrus.Warnf("创建复合索引失败 (%s): %v", ddl, err)
		}
	}

	backfillPermanentTrafficIfEmpty(db)
}

// backfillPermanentTrafficIfEmpty 首次升级时将已有的 router_histories / devices_histories 迁移进永久归档表
func backfillPermanentTrafficIfEmpty(db *gorm.DB) {
	var rtsCount int64
	db.Model(&RouterTrafficStat{}).Count(&rtsCount)
	if rtsCount == 0 {
		var rHist []RouterHistory
		db.Order("id asc").Find(&rHist)
		if len(rHist) > 0 {
			logrus.Infof("检测到已有 %d 条路由器历史记录，正在回填至永久流量归档表...", len(rHist))
			type rKey struct {
				num  int
				hour string
			}
			bucketMap := make(map[rKey]*RouterTrafficStat)
			orderedKeys := make([]rKey, 0, 256)
			prevUp := make(map[int]int64)
			prevDown := make(map[int]int64)
			seenRouter := make(map[int]bool)

			for _, row := range rHist {
				rn := row.RouterNum
				var dUp, dDown int64
				if seenRouter[rn] {
					dUp = calcTrafficDelta(prevUp[rn], row.UpTotal)
					dDown = calcTrafficDelta(prevDown[rn], row.DownTotal)
				} else {
					seenRouter[rn] = true
				}
				prevUp[rn] = row.UpTotal
				prevDown[rn] = row.DownTotal

				hStr, dStr, mStr, yStr := formatTimeBuckets(row.CreatedAt)
				k := rKey{num: rn, hour: hStr}
				stat, exists := bucketMap[k]
				if !exists {
					stat = &RouterTrafficStat{
						RouterNum: rn,
						Ip:        row.Ip,
						StatHour:  hStr,
						StatDate:  dStr,
						StatMonth: mStr,
						StatYear:  yStr,
						UpdatedAt: row.CreatedAt,
					}
					bucketMap[k] = stat
					orderedKeys = append(orderedKeys, k)
				}
				stat.UpBytes += dUp
				stat.DownBytes += dDown
				if row.UpSpeed > stat.MaxUpSpeed {
					stat.MaxUpSpeed = row.UpSpeed
				}
				if row.DownSpeed > stat.MaxDownSpeed {
					stat.MaxDownSpeed = row.DownSpeed
				}
				stat.SampleCount++
				stat.UpdatedAt = row.CreatedAt
			}

			toInsert := make([]RouterTrafficStat, 0, len(orderedKeys))
			for _, k := range orderedKeys {
				toInsert = append(toInsert, *bucketMap[k])
			}
			_ = db.Transaction(func(tx *gorm.DB) error {
				if len(toInsert) > 0 {
					if err := tx.CreateInBatches(toInsert, 100).Error; err != nil {
						return err
					}
				}
				for rn := range seenRouter {
					cpKey := fmt.Sprintf("router:%d", rn)
					tx.Save(&TrafficCheckpoint{
						TargetKey:     cpKey,
						LastUpTotal:   prevUp[rn],
						LastDownTotal: prevDown[rn],
						UpdatedAt:     time.Now(),
					})
				}
				return nil
			})
			logrus.Infof("路由器历史流量回填完成，共生成 %d 个小时归档桶！", len(toInsert))
		}
	}

	var dtsCount int64
	db.Model(&DeviceTrafficStat{}).Count(&dtsCount)
	if dtsCount == 0 {
		var dHist []DevicesHistory
		db.Order("id asc").Find(&dHist)
		if len(dHist) > 0 {
			logrus.Infof("检测到已有 %d 条终端设备历史记录，正在回填至永久设备流量账本...", len(dHist))
			type dKey struct {
				mac  string
				date string
			}
			bucketMap := make(map[dKey]*DeviceTrafficStat)
			orderedKeys := make([]dKey, 0, 256)
			prevUp := make(map[string]int64)
			prevDown := make(map[string]int64)
			seenMac := make(map[string]bool)

			for _, row := range dHist {
				mac := strings.ToUpper(strings.TrimSpace(row.Mac))
				if mac == "" {
					continue
				}
				var dUp, dDown int64
				if seenMac[mac] {
					dUp = calcTrafficDelta(prevUp[mac], row.UpTotal)
					dDown = calcTrafficDelta(prevDown[mac], row.DownTotal)
				} else {
					seenMac[mac] = true
				}
				prevUp[mac] = row.UpTotal
				prevDown[mac] = row.DownTotal

				_, dStr, mStr, yStr := formatTimeBuckets(row.CreatedAt)
				k := dKey{mac: mac, date: dStr}
				stat, exists := bucketMap[k]
				if !exists {
					stat = &DeviceTrafficStat{
						Mac:       mac,
						RouterNum: 0,
						StatDate:  dStr,
						StatMonth: mStr,
						StatYear:  yStr,
						UpdatedAt: row.CreatedAt,
					}
					bucketMap[k] = stat
					orderedKeys = append(orderedKeys, k)
				}
				stat.UpBytes += dUp
				stat.DownBytes += dDown
				if row.UpSpeed > stat.MaxUpSpeed {
					stat.MaxUpSpeed = row.UpSpeed
				}
				if row.DownSpeed > stat.MaxDownSpeed {
					stat.MaxDownSpeed = row.DownSpeed
				}
				stat.UpdatedAt = row.CreatedAt
			}

			toInsert := make([]DeviceTrafficStat, 0, len(orderedKeys))
			for _, k := range orderedKeys {
				toInsert = append(toInsert, *bucketMap[k])
			}
			_ = db.Transaction(func(tx *gorm.DB) error {
				if len(toInsert) > 0 {
					if err := tx.CreateInBatches(toInsert, 100).Error; err != nil {
						return err
					}
				}
				for mac := range seenMac {
					tx.Save(&TrafficCheckpoint{
						TargetKey:     "dev:0:" + mac,
						LastUpTotal:   prevUp[mac],
						LastDownTotal: prevDown[mac],
						UpdatedAt:     time.Now(),
					})
				}
				return nil
			})
			logrus.Infof("终端设备历史流量回填完成，共生成 %d 条日级设备流量记录！", len(toInsert))
		}
	}
}

// recordRouterPermanentTraffic 增量写入路由器小时级永久流量账本
func recordRouterPermanentTraffic(tx *gorm.DB, routerNum int, ip string, now time.Time, upSpeed, downSpeed, upTotal, downTotal int64) error {
	cpKey := fmt.Sprintf("router:%d", routerNum)
	var cp TrafficCheckpoint
	var deltaUp, deltaDown int64

	err := tx.Where("target_key = ?", cpKey).First(&cp).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		cp = TrafficCheckpoint{
			TargetKey:     cpKey,
			LastUpTotal:   upTotal,
			LastDownTotal: downTotal,
			UpdatedAt:     now,
		}
		if err := tx.Create(&cp).Error; err != nil {
			return fmt.Errorf("create router checkpoint failed: %w", err)
		}
	} else if err == nil {
		deltaUp = calcTrafficDelta(cp.LastUpTotal, upTotal)
		deltaDown = calcTrafficDelta(cp.LastDownTotal, downTotal)
		cp.LastUpTotal = upTotal
		cp.LastDownTotal = downTotal
		cp.UpdatedAt = now
		if err := tx.Save(&cp).Error; err != nil {
			return fmt.Errorf("save router checkpoint failed: %w", err)
		}
	} else {
		return fmt.Errorf("query router checkpoint failed: %w", err)
	}

	hStr, dStr, mStr, yStr := formatTimeBuckets(now)
	var stat RouterTrafficStat
	err = tx.Where("router_num = ? AND stat_hour = ?", routerNum, hStr).First(&stat).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		stat = RouterTrafficStat{
			RouterNum:    routerNum,
			Ip:           ip,
			StatHour:     hStr,
			StatDate:     dStr,
			StatMonth:    mStr,
			StatYear:     yStr,
			UpBytes:      deltaUp,
			DownBytes:    deltaDown,
			MaxUpSpeed:   upSpeed,
			MaxDownSpeed: downSpeed,
			SampleCount:  1,
			UpdatedAt:    now,
		}
		if err := tx.Create(&stat).Error; err != nil {
			return fmt.Errorf("create router traffic stat failed: %w", err)
		}
	} else if err == nil {
		stat.UpBytes += deltaUp
		stat.DownBytes += deltaDown
		if upSpeed > stat.MaxUpSpeed {
			stat.MaxUpSpeed = upSpeed
		}
		if downSpeed > stat.MaxDownSpeed {
			stat.MaxDownSpeed = downSpeed
		}
		stat.Ip = ip
		stat.SampleCount++
		stat.UpdatedAt = now
		if err := tx.Save(&stat).Error; err != nil {
			return fmt.Errorf("save router traffic stat failed: %w", err)
		}
	} else {
		return fmt.Errorf("query router traffic stat failed: %w", err)
	}
	return nil
}

// recordDevicePermanentTraffic 按 routerNum + mac 独立增量写入终端设备日级永久流量账本（避免多路由/Mesh 串表与跳变）
func recordDevicePermanentTraffic(tx *gorm.DB, routerNum int, mac, devName string, now time.Time, upSpeed, downSpeed, upTotal, downTotal int64) error {
	mac = strings.ToUpper(strings.TrimSpace(mac))
	if mac == "" {
		return nil
	}
	cpKey := fmt.Sprintf("dev:%d:%s", routerNum, mac)
	var cp TrafficCheckpoint
	var deltaUp, deltaDown int64

	err := tx.Where("target_key = ?", cpKey).First(&cp).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// 兼容旧版未带 routerNum 的 checkpoint 键（平滑过渡到 router 0，避免升级瞬间重复计入）
		legacyFound := false
		if routerNum == 0 {
			var legacyCP TrafficCheckpoint
			if tx.Where("target_key = ?", "dev:"+mac).First(&legacyCP).Error == nil {
				deltaUp = calcTrafficDelta(legacyCP.LastUpTotal, upTotal)
				deltaDown = calcTrafficDelta(legacyCP.LastDownTotal, downTotal)
				legacyFound = true
			}
		}
		cp = TrafficCheckpoint{
			TargetKey:     cpKey,
			DevName:       devName,
			LastUpTotal:   upTotal,
			LastDownTotal: downTotal,
			UpdatedAt:     now,
		}
		if err := tx.Create(&cp).Error; err != nil {
			return fmt.Errorf("create device checkpoint failed: %w", err)
		}
		if !legacyFound {
			deltaUp, deltaDown = 0, 0
		}
	} else if err == nil {
		deltaUp = calcTrafficDelta(cp.LastUpTotal, upTotal)
		deltaDown = calcTrafficDelta(cp.LastDownTotal, downTotal)
		if devName != "" {
			cp.DevName = devName
		}
		cp.LastUpTotal = upTotal
		cp.LastDownTotal = downTotal
		cp.UpdatedAt = now
		if err := tx.Save(&cp).Error; err != nil {
			return fmt.Errorf("save device checkpoint failed: %w", err)
		}
	} else {
		return fmt.Errorf("query device checkpoint failed: %w", err)
	}

	// 若该设备早期回填记录没有设备名，顺带补齐名称
	if devName != "" {
		if err := tx.Model(&DeviceTrafficStat{}).Where("router_num = ? AND mac = ? AND (dev_name = '' OR dev_name IS NULL)", routerNum, mac).Update("dev_name", devName).Error; err != nil {
			return fmt.Errorf("backfill device name failed: %w", err)
		}
	}

	_, dStr, mStr, yStr := formatTimeBuckets(now)
	var stat DeviceTrafficStat
	err = tx.Where("router_num = ? AND mac = ? AND stat_date = ?", routerNum, mac, dStr).First(&stat).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		stat = DeviceTrafficStat{
			Mac:          mac,
			DevName:      devName,
			RouterNum:    routerNum,
			StatDate:     dStr,
			StatMonth:    mStr,
			StatYear:     yStr,
			UpBytes:      deltaUp,
			DownBytes:    deltaDown,
			MaxUpSpeed:   upSpeed,
			MaxDownSpeed: downSpeed,
			UpdatedAt:    now,
		}
		if err := tx.Create(&stat).Error; err != nil {
			return fmt.Errorf("create device traffic stat failed: %w", err)
		}
	} else if err == nil {
		stat.UpBytes += deltaUp
		stat.DownBytes += deltaDown
		if devName != "" {
			stat.DevName = devName
		}
		if upSpeed > stat.MaxUpSpeed {
			stat.MaxUpSpeed = upSpeed
		}
		if downSpeed > stat.MaxDownSpeed {
			stat.MaxDownSpeed = downSpeed
		}
		stat.RouterNum = routerNum
		stat.UpdatedAt = now
		if err := tx.Save(&stat).Error; err != nil {
			return fmt.Errorf("save device traffic stat failed: %w", err)
		}
	} else {
		return fmt.Errorf("query device traffic stat failed: %w", err)
	}
	return nil
}

// StatusFetcher 用于拉取指定路由器的 /misystem/status 数据
type StatusFetcher func(routernum int) (map[string]interface{}, error)

// Savetodb 并发拉取多台路由器状态后，依次写入近期高频滚动表与永久增量流量归档表
func Savetodb(databasePath string, dev []config.Dev, tokens map[int]string, maxsaved int, fetcher ...StatusFetcher) {
	db, err := getDB(databasePath)
	if err != nil {
		logrus.Errorf("历史采样打开数据库失败: %v", err)
		return
	}

	var fetchFn StatusFetcher
	if len(fetcher) > 0 && fetcher[0] != nil {
		fetchFn = fetcher[0]
	}

	type routerSample struct {
		routerNum int
		ip        string
		cpuLoad   int
		cpuTp     int
		memUsage  int
		upSpeed   int64
		downSpeed int64
		upTotal   int64
		downTotal int64
		deviceNum int
		devs      []interface{}
		valid     bool
	}

	now := time.Now()
	samples := make([]routerSample, len(dev))

	// 阶段 1：并发拉取所有路由器状态，避免单台离线/超时拖慢其他路由器的采样周期
	var wg sync.WaitGroup
	for i, d := range dev {
		wg.Add(1)
		go func(routerNum int, item config.Dev) {
			defer wg.Done()
			var (
				result map[string]interface{}
				reqErr error
			)
			if fetchFn != nil {
				result, reqErr = fetchFn(routerNum)
			} else {
				var tok string
				if tokens != nil {
					tok = tokens[routerNum]
				}
				result, reqErr = fetchRouterStatusHTTP(item.IP, tok)
			}
			if reqErr != nil || result == nil {
				logrus.Warnf("历史采样跳过离线或异常路由器 #%d (%s): %v", routerNum, item.IP, reqErr)
				return
			}

			cpuLoad, cpuTp, memUsage, upSpeed, downSpeed, upTotal, downTotal, deviceNum, devs, ok := parseRouterStats(result)
			if !ok {
				logrus.Warnf("路由器 #%d (%s) 返回的状态结构不完整，跳过本次采样入库", routerNum, item.IP)
				return
			}

			samples[routerNum] = routerSample{
				routerNum: routerNum,
				ip:        item.IP,
				cpuLoad:   cpuLoad,
				cpuTp:     cpuTp,
				memUsage:  memUsage,
				upSpeed:   upSpeed,
				downSpeed: downSpeed,
				upTotal:   upTotal,
				downTotal: downTotal,
				deviceNum: deviceNum,
				devs:      devs,
				valid:     true,
			}
		}(i, d)
	}
	wg.Wait()

	// 阶段 2：按路由器串行提交 SQLite 事务（配合单连接 WAL，无锁竞争）
	for _, s := range samples {
		if !s.valid {
			continue
		}
		routerNum := s.routerNum
		ip := s.ip

		txErr := db.Transaction(func(tx *gorm.DB) error {
			// 1. 写入永久路由器流量账本（永不随 maxsaved 删除）
			if err := recordRouterPermanentTraffic(tx, routerNum, ip, now, s.upSpeed, s.downSpeed, s.upTotal, s.downTotal); err != nil {
				return err
			}

			// 2. 写入近期细粒度滚动采样表，并使用单条索引 SQL 裁剪超限旧记录（无需 COUNT(*)）
			if err := tx.Create(&RouterHistory{
				Ip:        ip,
				RouterNum: routerNum,
				Cpu:       s.cpuLoad,
				Cpu_tp:    s.cpuTp,
				Mem:       s.memUsage,
				UpSpeed:   s.upSpeed,
				DownSpeed: s.downSpeed,
				UpTotal:   s.upTotal,
				DownTotal: s.downTotal,
				DeviceNum: s.deviceNum,
			}).Error; err != nil {
				return fmt.Errorf("insert router_histories failed: %w", err)
			}
			if maxsaved > 0 {
				if err := tx.Exec(
					"DELETE FROM router_histories WHERE router_num = ? AND id IN (SELECT id FROM router_histories WHERE router_num = ? ORDER BY id DESC LIMIT -1 OFFSET ?);",
					routerNum, routerNum, maxsaved,
				).Error; err != nil {
					return fmt.Errorf("prune router_histories failed: %w", err)
				}
			}

			// 3. 遍历在线终端写入永久设备账本 + 近期滚动表
			for _, devItem := range s.devs {
				devMap, isMap := devItem.(map[string]interface{})
				if !isMap || devMap == nil {
					continue
				}

				macVal, _ := devMap["mac"].(string)
				if macVal == "" {
					continue
				}

				var info DeviceInfo
				data, mErr := json.Marshal(devMap)
				if mErr != nil || json.Unmarshal(data, &info) != nil {
					info = parseDeviceInfoFallback(devMap, macVal)
				}
				info.Mac = strings.ToUpper(strings.TrimSpace(info.Mac))
				if info.Mac == "" {
					continue
				}

				// 永久设备流量归档
				if err := recordDevicePermanentTraffic(tx, routerNum, info.Mac, info.DevName, now, info.UpSpeed, info.DownSpeed, info.UploadTotal, info.DownloadTotal); err != nil {
					return err
				}

				// 近期细粒度设备采样滚动表
				if err := tx.Create(&DevicesHistory{
					Mac:       info.Mac,
					UpSpeed:   info.UpSpeed,
					DownSpeed: info.DownSpeed,
					UpTotal:   info.UploadTotal,
					DownTotal: info.DownloadTotal,
				}).Error; err != nil {
					return fmt.Errorf("insert devices_histories failed: %w", err)
				}
				if maxsaved > 0 {
					if err := tx.Exec(
						"DELETE FROM devices_histories WHERE mac = ? AND id IN (SELECT id FROM devices_histories WHERE mac = ? ORDER BY id DESC LIMIT -1 OFFSET ?);",
						info.Mac, info.Mac, maxsaved,
					).Error; err != nil {
						return fmt.Errorf("prune devices_histories failed: %w", err)
					}
				}
			}
			return nil
		})
		if txErr != nil {
			logrus.Errorf("路由器 #%d (%s) 历史采样写入事务失败（已回滚）: %v", routerNum, ip, txErr)
		}
	}
}

// GetLongTermRouterTraffic 查询永久保存的路由器历史流量汇总与按时/天/月/年聚合趋势
func GetLongTermRouterTraffic(databasePath string, routerNum int, granularity string, rangeKey string) LongTermRouterTrafficResult {
	res := LongTermRouterTrafficResult{
		Series: []TrafficBucketPoint{},
	}
	db, err := getDB(databasePath)
	if err != nil {
		logrus.Errorf("查询长期路由器流量打开数据库失败: %v", err)
		return res
	}

	now := time.Now().In(statZone)
	todayStr := now.Format("2006-01-02")
	monthStr := now.Format("2006-01")
	yearStr := now.Format("2006")

	type sumRow struct {
		Up   int64
		Down int64
	}
	var s sumRow

	db.Model(&RouterTrafficStat{}).Select("COALESCE(SUM(up_bytes),0) as up, COALESCE(SUM(down_bytes),0) as down").
		Where("router_num = ? AND stat_date = ?", routerNum, todayStr).Scan(&s)
	res.Summary.TodayUp, res.Summary.TodayDown = s.Up, s.Down

	s = sumRow{}
	db.Model(&RouterTrafficStat{}).Select("COALESCE(SUM(up_bytes),0) as up, COALESCE(SUM(down_bytes),0) as down").
		Where("router_num = ? AND stat_month = ?", routerNum, monthStr).Scan(&s)
	res.Summary.MonthUp, res.Summary.MonthDown = s.Up, s.Down

	s = sumRow{}
	db.Model(&RouterTrafficStat{}).Select("COALESCE(SUM(up_bytes),0) as up, COALESCE(SUM(down_bytes),0) as down").
		Where("router_num = ? AND stat_year = ?", routerNum, yearStr).Scan(&s)
	res.Summary.YearUp, res.Summary.YearDown = s.Up, s.Down

	s = sumRow{}
	db.Model(&RouterTrafficStat{}).Select("COALESCE(SUM(up_bytes),0) as up, COALESCE(SUM(down_bytes),0) as down").
		Where("router_num = ?", routerNum).Scan(&s)
	res.Summary.TotalUp, res.Summary.TotalDown = s.Up, s.Down

	db.Model(&RouterTrafficStat{}).Where("router_num = ?", routerNum).Count(&res.Summary.TotalHoursSaved)

	var firstRow RouterTrafficStat
	if err := db.Where("router_num = ?", routerNum).Order("stat_hour asc").First(&firstRow).Error; err == nil {
		res.Summary.FirstRecordDate = firstRow.StatDate
	}

	groupCol := "stat_date"
	switch granularity {
	case "hour":
		groupCol = "stat_hour"
	case "month":
		groupCol = "stat_month"
	case "year":
		groupCol = "stat_year"
	default:
		groupCol = "stat_date"
	}

	q := db.Model(&RouterTrafficStat{}).
		Select(fmt.Sprintf("%s as period, COALESCE(SUM(up_bytes),0) as up_bytes, COALESCE(SUM(down_bytes),0) as down_bytes, COALESCE(SUM(up_bytes + down_bytes),0) as total_bytes, COALESCE(MAX(max_up_speed),0) as max_up_speed, COALESCE(MAX(max_down_speed),0) as max_down_speed", groupCol)).
		Where("router_num = ?", routerNum)

	if cutoff := computeStartDate(now, rangeKey); cutoff != "" {
		q = q.Where("stat_date >= ?", cutoff)
	}

	q.Group(groupCol).Order("period asc").Scan(&res.Series)
	return res
}

// GetDeviceTrafficLeaderboard 查询全网所有历史设备（含已离线设备）在指定周期内的累计流量排行榜
func GetDeviceTrafficLeaderboard(databasePath string, routerNum int, rangeKey string) []DeviceTrafficLeaderboardItem {
	items := []DeviceTrafficLeaderboardItem{}
	db, err := getDB(databasePath)
	if err != nil {
		logrus.Errorf("查询设备长期流量榜打开数据库失败: %v", err)
		return items
	}

	now := time.Now().In(statZone)
	q := db.Model(&DeviceTrafficStat{}).
		Select("mac, MAX(dev_name) as dev_name, COALESCE(SUM(up_bytes),0) as up_bytes, COALESCE(SUM(down_bytes),0) as down_bytes, COALESCE(SUM(up_bytes + down_bytes),0) as total_bytes, COALESCE(MAX(max_up_speed),0) as max_up_speed, COALESCE(MAX(max_down_speed),0) as max_down_speed, MAX(stat_date) as last_active").
		Where("router_num = ?", routerNum)

	switch rangeKey {
	case "today":
		q = q.Where("stat_date = ?", now.Format("2006-01-02"))
	case "month":
		q = q.Where("stat_month = ?", now.Format("2006-01"))
	case "year":
		q = q.Where("stat_year = ?", now.Format("2006"))
	default:
		if cutoff := computeStartDate(now, rangeKey); cutoff != "" {
			q = q.Where("stat_date >= ?", cutoff)
		}
	}

	q.Group("mac").Order("total_bytes desc").Scan(&items)
	return items
}

// GetSingleDeviceLongTermTraffic 查询单台设备的永久按日/按月/按年流量趋势（routerNum >= 0 时按指定路由器过滤，避免多路由/Mesh 重复叠加）
func GetSingleDeviceLongTermTraffic(databasePath string, mac string, granularity string, routerNum int) []TrafficBucketPoint {
	series := []TrafficBucketPoint{}
	mac = strings.ToUpper(strings.TrimSpace(mac))
	if mac == "" {
		return series
	}
	db, err := getDB(databasePath)
	if err != nil {
		return series
	}

	groupCol := "stat_date"
	switch granularity {
	case "month":
		groupCol = "stat_month"
	case "year":
		groupCol = "stat_year"
	default:
		groupCol = "stat_date"
	}

	q := db.Model(&DeviceTrafficStat{}).
		Select(fmt.Sprintf("%s as period, COALESCE(SUM(up_bytes),0) as up_bytes, COALESCE(SUM(down_bytes),0) as down_bytes, COALESCE(SUM(up_bytes + down_bytes),0) as total_bytes, COALESCE(MAX(max_up_speed),0) as max_up_speed, COALESCE(MAX(max_down_speed),0) as max_down_speed", groupCol)).
		Where("mac = ?", mac)
	if routerNum >= 0 {
		q = q.Where("router_num = ?", routerNum)
	}
	q.Group(groupCol).
		Order("period asc").
		Scan(&series)

	return series
}

func computeStartDate(now time.Time, rangeKey string) string {
	switch rangeKey {
	case "7d":
		return now.AddDate(0, 0, -6).Format("2006-01-02")
	case "30d":
		return now.AddDate(0, 0, -29).Format("2006-01-02")
	case "90d":
		return now.AddDate(0, 0, -89).Format("2006-01-02")
	case "1y":
		return now.AddDate(-1, 0, 0).Format("2006-01-02")
	default:
		return ""
	}
}

func GetRouterHistory(databasePath string, routernum int) []RouterHistory {
	history := []RouterHistory{}
	db, err := getDB(databasePath)
	if err != nil {
		logrus.Errorf("查询路由器历史打开数据库失败: %v", err)
		return history
	}

	db.Where("router_num = ?", routernum).Find(&history)
	return history
}

func GetDeviceHistory(databasePath string, deviceMac string) []DevicesHistory {
	history := []DevicesHistory{}
	db, err := getDB(databasePath)
	if err != nil {
		logrus.Errorf("查询设备历史打开数据库失败: %v", err)
		return history
	}

	upper := strings.ToUpper(strings.TrimSpace(deviceMac))
	lower := strings.ToLower(upper)
	db.Where("mac IN ?", []string{upper, lower}).Find(&history)
	return history
}

func fetchRouterStatusHTTP(ip string, token string) (map[string]interface{}, error) {
	if token == "" {
		return nil, fmt.Errorf("empty token")
	}
	url := fmt.Sprintf("http://%s/cgi-bin/luci/;stok=%s/api/misystem/status", ip, token)
	resp, err := statusHTTPClient.Get(url)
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
	devName, _ := devMap["devname"].(string)
	upSpd, _ := toFloat64(devMap["upspeed"])
	downSpd, _ := toFloat64(devMap["downspeed"])
	upTot, _ := toFloat64(devMap["upload"])
	downTot, _ := toFloat64(devMap["download"])
	return DeviceInfo{
		DevName:       devName,
		Mac:           mac,
		UpSpeed:       int64(upSpd),
		DownSpeed:     int64(downSpd),
		UploadTotal:   int64(upTot),
		DownloadTotal: int64(downTot),
	}
}

func parseRouterStats(result map[string]interface{}) (int, int, int, int64, int64, int64, int64, int, []interface{}, bool) {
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
		int64(upspeedTemp), int64(downspeedTemp), int64(uploadtotalTemp), int64(downloadtotalTemp),
		devicenumNow, devs, true
}

func GetCpuPercent() float64 {
	percent, err := cpu.Percent(time.Second, false)
	if err != nil || len(percent) == 0 {
		return 0
	}
	return percent[0] / 100
}
