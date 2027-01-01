package login

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"time"

	"github.com/sirupsen/logrus"
)

// ErrAuthRejected 表示路由器明确拒绝了登录凭据（密码错误或未配置）
var ErrAuthRejected = errors.New("router authentication rejected")

// GetToken 每次调用使用局部变量，避免并发读写包级全局变量引发竞态

var sharedHTTPClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	},
}

func createNonce() string {
	typeVar := 0
	deviceID := "00:e0:4f:27:3d:09" //MAC
	timeVar := int(time.Now().Unix())
	randomVar := rand.Intn(10000)
	return fmt.Sprintf("%d_%s_%d_%d", typeVar, deviceID, timeVar, randomVar)
}

func hashPassword(pwd string, nonce string, key string) string {
	pwdKey := pwd + key
	pwdKeyHash := sha1.New()
	pwdKeyHash.Write([]byte(pwdKey))
	pwdKeyHashStr := fmt.Sprintf("%x", pwdKeyHash.Sum(nil))

	noncePwdKey := nonce + pwdKeyHashStr
	noncePwdKeyHash := sha1.New()
	noncePwdKeyHash.Write([]byte(noncePwdKey))
	noncePwdKeyHashStr := fmt.Sprintf("%x", noncePwdKeyHash.Sum(nil))

	return noncePwdKeyHashStr
}
func newhashPassword(pwd string, nonce string, key string) string {
	pwdKey := pwd + key
	pwdKeyHash := sha256.Sum256([]byte(pwdKey))
	pwdKeyHashStr := hex.EncodeToString(pwdKeyHash[:])

	noncePwdKey := nonce + pwdKeyHashStr
	noncePwdKeyHash := sha256.Sum256([]byte(noncePwdKey))
	noncePwdKeyHashStr := hex.EncodeToString(noncePwdKeyHash[:])

	return noncePwdKeyHashStr
}
func getrouterinfo(ip string) (bool, string, string, error) {
	// 发送 GET 请求，复用全局 Keep-Alive 连接池，设置 5 秒超时
	ourl := fmt.Sprintf("http://%s/cgi-bin/luci/api/xqsystem/init_info", ip)
	response, err := sharedHTTPClient.Get(ourl)
	if err != nil {
		return false, "", "", fmt.Errorf("GET init_info failed: %w", err)
	}
	defer response.Body.Close()
	// 读取响应内容
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return false, "", "", fmt.Errorf("read body failed: %w", err)
	}

	// 解析 JSON
	var data map[string]interface{}
	err = json.Unmarshal(body, &data)
	if err != nil {
		return false, "", "", fmt.Errorf("unmarshal init_info failed: %w", err)
	}
	//提取routername
	var routernameStr string
	var hardwareStr string
	if v, ok := data["routername"].(string); ok {
		routernameStr = v
	}
	if v, ok := data["hardware"].(string); ok {
		hardwareStr = v
	}
	logrus.Debug("Router model: " + hardwareStr)
	logrus.Debug("Router name: " + routernameStr)
	// 检查 newEncryptMode
	newEncryptMode, ok := data["newEncryptMode"].(float64)
	if !ok {
		logrus.Debug("Using old encryption mode")
		return false, routernameStr, hardwareStr, nil
	}

	if newEncryptMode != 0 {
		logrus.Debug("Using new encryption mode")
		logrus.Info("The current router may not be able to fetch certain data properly!")
		return true, routernameStr, hardwareStr, nil
	}
	return false, routernameStr, hardwareStr, nil
}

func CheckRouterAvailability(ip string) bool {
	for i := range 5 {
		resp, err := sharedHTTPClient.Get("http://" + ip)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return true
		}
		logrus.Info("Router " + ip + " is not available, retrying for " + fmt.Sprint(i+1) + " times... Error details:")
		logrus.Info(err)
		time.Sleep(2 * time.Second)
	}

	return false
}

func GetToken(password string, key string, ip string, skipCheck bool) (string, string, string, error) {
	logrus.Debug("Checking router availability...")
	if !skipCheck {
		if !CheckRouterAvailability(ip) {
			return "", "", "", fmt.Errorf("router is not available (check ping failed)")
		}
	} else {
		logrus.Debug("Skipping router availability check.")
	}
	logrus.Debug("Getting router information...")
	newEncryptMode, routername, hardware, err := getrouterinfo(ip)
	if err != nil {
		return "", "", "", fmt.Errorf("getting router info failed: %w", err)
	}
	logrus.Info("Updating token...")
	nonce := createNonce()

	if password == "" {
		logrus.Errorf("Router %s password is empty, please check configuration", ip)
		return "", "", "", fmt.Errorf("%w: password is empty", ErrAuthRejected)
	}

	var hashedPassword string

	if newEncryptMode {
		hashedPassword = newhashPassword(password, nonce, key)
	} else {
		hashedPassword = hashPassword(password, nonce, key)
	}

	ourl := fmt.Sprintf("http://%s/cgi-bin/luci/api/xqsystem/login", ip)
	params := url.Values{}
	params.Set("username", "admin")
	params.Set("password", hashedPassword)
	params.Set("logtype", "2")
	params.Set("nonce", nonce)

	// 复用全局 Keep-Alive 连接池，带有 5 秒严格超时限制，防止掉线长久等待堵塞
	resp, err := sharedHTTPClient.PostForm(ourl, params)
	if err != nil {
		// 🚨 网络掉线或网络不可达，只优雅返回 error，绝不执行 os.Exit 崩溃！
		return "", "", "", fmt.Errorf("login connection error (router might be offline or restarting): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", "", fmt.Errorf("login request returned HTTP %d (router or proxy might be unavailable)", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to read login response body: %w", err)
	}
	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil || result == nil {
		return "", "", "", fmt.Errorf("invalid JSON from router login (router or proxy might be restarting): %w", err)
	}
	codeFloat, hasCode := result["code"].(float64)
	if !hasCode {
		return "", "", "", fmt.Errorf("router login response missing 'code' field: %s", string(body))
	}
	code := int(codeFloat)

	var token string
	if code == 0 {
		tok, ok := result["token"].(string)
		if !ok || tok == "" {
			return "", "", "", fmt.Errorf("router login succeeded (code=0) but returned invalid token: %v", result["token"])
		}
		logrus.Debug("Current token: " + tok)
		token = tok
	} else {
		// 认证被路由器拒绝时返回 ErrAuthRejected，由上层按单台路由器进入长冷却期，
		// 既避免持续错误登录被路由器拉黑，也不再调用 os.Exit(1) 误杀其他正常路由器和未刷盘的数据库
		logrus.Errorf("Router %s login failed! Authentication rejected (code=%d). Please check configuration. Response: %s", ip, code, string(body))
		return "", "", "", fmt.Errorf("%w (code=%d): %s", ErrAuthRejected, code, string(body))
	}
	return token, routername, hardware, nil
}
