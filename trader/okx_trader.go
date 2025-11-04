package trader

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const okxBaseURL = "https://www.okx.com"

type okxAPIResponse struct {
	Code string          `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

type okxInstrument struct {
	InstID         string
	ContractValue  float64
	LotSize        float64
	MinSize        float64
	TickSize       float64
	LotPrecision   int
	PricePrecision int
}

type okxOrderResponse struct {
	OrdID   string `json:"ordId"`
	ClOrdID string `json:"clOrdId"`
	SCode   string `json:"sCode"`
	SMsg    string `json:"sMsg"`
}

// OKXTrader implements the Trader interface for OKX perpetual swaps.
type OKXTrader struct {
	apiKey     string
	secretKey  string
	passphrase string
	simulated  bool

	httpClient *http.Client
	marginMode string

	cacheDuration time.Duration

	balanceCache     map[string]interface{}
	balanceCacheTime time.Time
	balanceMutex     sync.RWMutex

	positionsCache     []map[string]interface{}
	positionsCacheTime time.Time
	positionsMutex     sync.RWMutex

	instrumentCache map[string]*okxInstrument
	instrumentMutex sync.RWMutex
}

// NewOKXTrader creates a new OKX trader.
func NewOKXTrader(apiKey, secretKey, passphrase string, simulated bool) (*OKXTrader, error) {
	if apiKey == "" || secretKey == "" || passphrase == "" {
		return nil, fmt.Errorf("OKX API配置不完整")
	}

	trader := &OKXTrader{
		apiKey:          apiKey,
		secretKey:       secretKey,
		passphrase:      passphrase,
		simulated:       simulated,
		httpClient:      &http.Client{Timeout: 15 * time.Second},
		marginMode:      "cross",
		cacheDuration:   15 * time.Second,
		instrumentCache: make(map[string]*okxInstrument),
	}

	if err := trader.ensureNetMode(); err != nil {
		log.Printf("⚠️ OKX设置单向持仓模式失败: %v", err)
	}

	return trader, nil
}

// GetBalance returns account balance with caching.
func (t *OKXTrader) GetBalance() (map[string]interface{}, error) {
	t.balanceMutex.RLock()
	if t.balanceCache != nil && time.Since(t.balanceCacheTime) < t.cacheDuration {
		cacheAge := time.Since(t.balanceCacheTime)
		t.balanceMutex.RUnlock()
		log.Printf("✓ 使用缓存的OKX账户余额（缓存时间: %.1f秒前）", cacheAge.Seconds())
		return t.balanceCache, nil
	}
	t.balanceMutex.RUnlock()

	params := map[string]string{"ccy": "USDT"}
	data, err := t.doRequest(http.MethodGet, "/api/v5/account/balance", params, nil)
	if err != nil {
		return nil, fmt.Errorf("获取OKX账户余额失败: %w", err)
	}

	type balanceDetail struct {
		Ccy      string `json:"ccy"`
		AvailBal string `json:"availBal"`
		Upl      string `json:"upl"`
	}
	type balanceResp struct {
		TotalEq string          `json:"totalEq"`
		Details []balanceDetail `json:"details"`
	}

	var balances []balanceResp
	if err := json.Unmarshal(data, &balances); err != nil {
		return nil, fmt.Errorf("解析OKX余额响应失败: %w", err)
	}
	if len(balances) == 0 {
		return nil, fmt.Errorf("OKX余额数据为空")
	}

	totalWalletBalance, _ := strconv.ParseFloat(balances[0].TotalEq, 64)

	availableBalance := 0.0
	totalUnrealized := 0.0
	for _, detail := range balances[0].Details {
		if strings.ToUpper(detail.Ccy) != "USDT" {
			continue
		}
		if v, err := strconv.ParseFloat(detail.AvailBal, 64); err == nil {
			availableBalance = v
		}
		if v, err := strconv.ParseFloat(detail.Upl, 64); err == nil {
			totalUnrealized += v
		}
	}

	result := map[string]interface{}{
		"totalWalletBalance":   totalWalletBalance,
		"availableBalance":     availableBalance,
		"totalUnrealizedProfit": totalUnrealized,
	}

	t.balanceMutex.Lock()
	t.balanceCache = result
	t.balanceCacheTime = time.Now()
	t.balanceMutex.Unlock()

	return result, nil
}

// GetPositions returns current positions with caching.
func (t *OKXTrader) GetPositions() ([]map[string]interface{}, error) {
	t.positionsMutex.RLock()
	if t.positionsCache != nil && time.Since(t.positionsCacheTime) < t.cacheDuration {
		cacheAge := time.Since(t.positionsCacheTime)
		t.positionsMutex.RUnlock()
		log.Printf("✓ 使用缓存的OKX持仓信息（缓存时间: %.1f秒前）", cacheAge.Seconds())
		return t.positionsCache, nil
	}
	t.positionsMutex.RUnlock()

	params := map[string]string{
		"instType": "SWAP",
	}
	data, err := t.doRequest(http.MethodGet, "/api/v5/account/positions", params, nil)
	if err != nil {
		return nil, fmt.Errorf("获取OKX持仓失败: %w", err)
	}

	type positionResp struct {
		InstID string `json:"instId"`
		PosSide string `json:"posSide"`
		Pos    string `json:"pos"`
		AvgPx  string `json:"avgPx"`
		MarkPx string `json:"markPx"`
		Upl    string `json:"upl"`
		Lever  string `json:"lever"`
		LiqPx  string `json:"liqPx"`
	}

	var positionsResp []positionResp
	if err := json.Unmarshal(data, &positionsResp); err != nil {
		return nil, fmt.Errorf("解析OKX持仓响应失败: %w", err)
	}

	result := make([]map[string]interface{}, 0, len(positionsResp))
	for _, pos := range positionsResp {
		sizeContracts, err := strconv.ParseFloat(pos.Pos, 64)
		if err != nil || sizeContracts == 0 {
			continue
		}

		instrument, err := t.getInstrumentByID(pos.InstID)
		if err != nil {
			log.Printf("⚠️ 获取OKX合约信息失败(%s): %v", pos.InstID, err)
			continue
		}

		symbol := fromOKXInstrument(pos.InstID)
		baseSize := math.Abs(sizeContracts) * instrument.ContractValue
		side := strings.ToLower(pos.PosSide)
		if side == "net" {
			if sizeContracts >= 0 {
				side = "long"
			} else {
				side = "short"
			}
		}

		positionAmt := baseSize
		if side == "short" {
			positionAmt = -baseSize
		}

		entryPrice, _ := strconv.ParseFloat(pos.AvgPx, 64)
		markPrice, _ := strconv.ParseFloat(pos.MarkPx, 64)
		unrealized, _ := strconv.ParseFloat(pos.Upl, 64)
		leverage, _ := strconv.ParseFloat(pos.Lever, 64)
		liqPrice, _ := strconv.ParseFloat(pos.LiqPx, 64)

		posMap := map[string]interface{}{
			"symbol":           symbol,
			"positionAmt":      positionAmt,
			"entryPrice":       entryPrice,
			"markPrice":        markPrice,
			"unRealizedProfit": unrealized,
			"leverage":         leverage,
			"liquidationPrice": liqPrice,
			"side":             side,
		}
		result = append(result, posMap)
	}

	t.positionsMutex.Lock()
	t.positionsCache = result
	t.positionsCacheTime = time.Now()
	t.positionsMutex.Unlock()

	return result, nil
}

// SetMarginMode switches between cross and isolated margin.
func (t *OKXTrader) SetMarginMode(symbol string, isCrossMargin bool) error {
	instID := toOKXInstrument(symbol)
	mode := "isolated"
	if isCrossMargin {
		mode = "cross"
	}

	body := map[string]string{
		"instId":  instID,
		"mgnMode": mode,
	}

	_, err := t.doRequest(http.MethodPost, "/api/v5/account/set-margin-mode", nil, body)
	if err != nil {
		log.Printf("⚠️ 设置OKX仓位模式失败(%s): %v", symbol, err)
		// 不中断流程
	} else {
		t.marginMode = mode
		log.Printf("  ✓ %s 仓位模式已设置为 %s", symbol, mode)
	}
	return nil
}

// SetLeverage sets leverage for the instrument.
func (t *OKXTrader) SetLeverage(symbol string, leverage int) error {
	if leverage <= 0 {
		return nil
	}

	instID := toOKXInstrument(symbol)
	body := map[string]string{
		"instId":  instID,
		"lever":   strconv.Itoa(leverage),
		"mgnMode": t.marginMode,
	}

	_, err := t.doRequest(http.MethodPost, "/api/v5/account/set-leverage", nil, body)
	if err != nil {
		return fmt.Errorf("设置OKX杠杆失败: %w", err)
	}

	log.Printf("  ✓ %s 杠杆已设置为 %dx", symbol, leverage)
	// OKX不需要冷却等待
	return nil
}

// OpenLong opens a long position.
func (t *OKXTrader) OpenLong(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	if err := t.CancelAllOrders(symbol); err != nil {
		log.Printf("  ⚠️ 取消OKX挂单失败: %v", err)
	}

	if err := t.SetLeverage(symbol, leverage); err != nil {
		return nil, err
	}

	sz, err := t.FormatQuantity(symbol, quantity)
	if err != nil {
		return nil, err
	}

	return t.placeOrder(symbol, "buy", sz, false, leverage)
}

// OpenShort opens a short position.
func (t *OKXTrader) OpenShort(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	if err := t.CancelAllOrders(symbol); err != nil {
		log.Printf("  ⚠️ 取消OKX挂单失败: %v", err)
	}

	if err := t.SetLeverage(symbol, leverage); err != nil {
		return nil, err
	}

	sz, err := t.FormatQuantity(symbol, quantity)
	if err != nil {
		return nil, err
	}

	return t.placeOrder(symbol, "sell", sz, false, leverage)
}

// CloseLong closes an entire long position when quantity is 0.
func (t *OKXTrader) CloseLong(symbol string, quantity float64) (map[string]interface{}, error) {
	if quantity == 0 {
		positions, err := t.GetPositions()
		if err != nil {
			return nil, err
		}
		for _, pos := range positions {
			if pos["symbol"] == symbol && pos["side"] == "long" {
				quantity = pos["positionAmt"].(float64)
				break
			}
		}
		if quantity == 0 {
			return nil, fmt.Errorf("没有找到 %s 的多仓", symbol)
		}
	}

	sz, err := t.FormatQuantity(symbol, quantity)
	if err != nil {
		return nil, err
	}

	order, err := t.placeOrder(symbol, "sell", sz, true, 0)
	if err != nil {
		return nil, err
	}

	if err := t.CancelAllOrders(symbol); err != nil {
		log.Printf("  ⚠️ 平多后取消挂单失败: %v", err)
	}

	return order, nil
}

// CloseShort closes an entire short position when quantity is 0.
func (t *OKXTrader) CloseShort(symbol string, quantity float64) (map[string]interface{}, error) {
	if quantity == 0 {
		positions, err := t.GetPositions()
		if err != nil {
			return nil, err
		}
		for _, pos := range positions {
			if pos["symbol"] == symbol && pos["side"] == "short" {
				quantity = -pos["positionAmt"].(float64)
				break
			}
		}
		if quantity == 0 {
			return nil, fmt.Errorf("没有找到 %s 的空仓", symbol)
		}
	}

	sz, err := t.FormatQuantity(symbol, quantity)
	if err != nil {
		return nil, err
	}

	order, err := t.placeOrder(symbol, "buy", sz, true, 0)
	if err != nil {
		return nil, err
	}

	if err := t.CancelAllOrders(symbol); err != nil {
		log.Printf("  ⚠️ 平空后取消挂单失败: %v", err)
	}

	return order, nil
}

// SetStopLoss is currently not implemented for OKX.
func (t *OKXTrader) SetStopLoss(symbol string, positionSide string, quantity, stopPrice float64) error {
	log.Printf("  ⚠️ OKX暂未自动设置止损 (symbol=%s position=%s)", symbol, positionSide)
	return nil
}

// SetTakeProfit is currently not implemented for OKX.
func (t *OKXTrader) SetTakeProfit(symbol string, positionSide string, quantity, takeProfitPrice float64) error {
	log.Printf("  ⚠️ OKX暂未自动设置止盈 (symbol=%s position=%s)", symbol, positionSide)
	return nil
}

// CancelAllOrders cancels all pending orders for a symbol.
func (t *OKXTrader) CancelAllOrders(symbol string) error {
	instID := toOKXInstrument(symbol)
	params := map[string]string{
		"instType": "SWAP",
		"instId":   instID,
	}

	data, err := t.doRequest(http.MethodGet, "/api/v5/trade/orders-pending", params, nil)
	if err != nil {
		return err
	}

	var orders []struct {
		OrdID string `json:"ordId"`
		ClOrdID string `json:"clOrdId"`
	}
	if err := json.Unmarshal(data, &orders); err != nil {
		return fmt.Errorf("解析OKX挂单失败: %w", err)
	}

	if len(orders) == 0 {
		return nil
	}

	for _, order := range orders {
		body := map[string]string{
			"instId": instID,
			"ordId":  order.OrdID,
		}
		if order.ClOrdID != "" {
			body["clOrdId"] = order.ClOrdID
		}

		if _, err := t.doRequest(http.MethodPost, "/api/v5/trade/cancel-order", nil, body); err != nil {
			log.Printf("⚠️ 取消OKX挂单失败 (ordId=%s): %v", order.OrdID, err)
		}
	}

	return nil
}

// GetMarketPrice returns the latest market price for the symbol.
func (t *OKXTrader) GetMarketPrice(symbol string) (float64, error) {
	instID := toOKXInstrument(symbol)
	params := map[string]string{
		"instId": instID,
	}

	data, err := t.doRequest(http.MethodGet, "/api/v5/market/ticker", params, nil)
	if err != nil {
		return 0, err
	}

	var tickers []struct {
		Last string `json:"last"`
	}
	if err := json.Unmarshal(data, &tickers); err != nil {
		return 0, fmt.Errorf("解析OKX行情失败: %w", err)
	}
	if len(tickers) == 0 {
		return 0, fmt.Errorf("OKX行情数据为空")
	}

	price, err := strconv.ParseFloat(tickers[0].Last, 64)
	if err != nil {
		return 0, fmt.Errorf("解析OKX价格失败: %w", err)
	}
	return price, nil
}

// FormatQuantity converts base asset quantity to contract size string that OKX expects.
func (t *OKXTrader) FormatQuantity(symbol string, quantity float64) (string, error) {
	if quantity <= 0 {
		return "", fmt.Errorf("数量必须大于0")
	}

	instrument, err := t.getInstrument(symbol)
	if err != nil {
		return "", err
	}

	contracts := quantity / instrument.ContractValue
	if contracts <= 0 {
		return "", fmt.Errorf("换算后的合约数量无效")
	}

	contracts = adjustToStep(contracts, instrument.LotSize)
	if contracts < instrument.MinSize {
		contracts = instrument.MinSize
	}

	return formatWithPrecision(contracts, instrument.LotPrecision), nil
}

// placeOrder places a market order on OKX.
func (t *OKXTrader) placeOrder(symbol, side, sz string, reduceOnly bool, leverage int) (map[string]interface{}, error) {
	instID := toOKXInstrument(symbol)

	body := map[string]string{
		"instId": instID,
		"tdMode": t.marginMode,
		"side":   side,
		"ordType": "market",
		"sz":     sz,
	}

	if reduceOnly {
		body["reduceOnly"] = "true"
	}
	if leverage > 0 {
		body["lever"] = strconv.Itoa(leverage)
	}

	data, err := t.doRequest(http.MethodPost, "/api/v5/trade/order", nil, body)
	if err != nil {
		return nil, err
	}

	var responses []okxOrderResponse
	if err := json.Unmarshal(data, &responses); err != nil {
		return nil, fmt.Errorf("解析OKX下单响应失败: %w", err)
	}
	if len(responses) == 0 {
		return nil, fmt.Errorf("OKX下单响应为空")
	}

	resp := responses[0]
	if resp.SCode != "0" {
		return nil, fmt.Errorf("OKX下单失败: %s", resp.SMsg)
	}

	result := map[string]interface{}{
		"orderId": resp.OrdID,
		"symbol":  symbol,
		"status":  "SUCCESS",
	}

	// 清除缓存
	t.positionsMutex.Lock()
	t.positionsCache = nil
	t.positionsMutex.Unlock()

	t.balanceMutex.Lock()
	t.balanceCache = nil
	t.balanceMutex.Unlock()

	log.Printf("✓ OKX下单成功: %s side=%s 数量=%s", symbol, side, sz)
	return result, nil
}

// doRequest executes an authenticated HTTP request against OKX REST API.
func (t *OKXTrader) doRequest(method, path string, params map[string]string, body interface{}) (json.RawMessage, error) {
	method = strings.ToUpper(method)

	requestPath := path
	if len(params) > 0 {
		values := url.Values{}
		for k, v := range params {
			values.Set(k, v)
		}
		query := values.Encode()
		if query != "" {
			requestPath = requestPath + "?" + query
		}
	}

	var payload []byte
	var err error
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("序列化请求体失败: %w", err)
		}
	} else {
		payload = []byte{}
	}

	timestamp := time.Now().UTC().Format(time.RFC3339Nano)
	prehash := timestamp + method + requestPath + string(payload)

	mac := hmac.New(sha256.New, []byte(t.secretKey))
	mac.Write([]byte(prehash))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	var bodyReader io.Reader
	if len(payload) > 0 {
		bodyReader = bytes.NewReader(payload)
	}

	req, err := http.NewRequest(method, okxBaseURL+requestPath, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("创建请求失败: %w", err)
	}

	req.Header.Set("OK-ACCESS-KEY", t.apiKey)
	req.Header.Set("OK-ACCESS-PASSPHRASE", t.passphrase)
	req.Header.Set("OK-ACCESS-SIGN", signature)
	req.Header.Set("OK-ACCESS-TIMESTAMP", timestamp)
	req.Header.Set("Content-Type", "application/json")
	if t.simulated {
		req.Header.Set("x-simulated-trading", "1")
	}

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求OKX API失败: %w", err)
	}
	defer resp.Body.Close()

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取OKX响应失败: %w", err)
	}

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("OKX API返回错误(%d): %s", resp.StatusCode, string(responseBody))
	}

	var apiResp okxAPIResponse
	if err := json.Unmarshal(responseBody, &apiResp); err != nil {
		return nil, fmt.Errorf("解析OKX响应失败: %w", err)
	}

	if apiResp.Code != "0" {
		return nil, fmt.Errorf("OKX API错误 (%s): %s", apiResp.Code, apiResp.Msg)
	}

	return apiResp.Data, nil
}

// ensureNetMode makes sure the account is in net position mode (one-way).
func (t *OKXTrader) ensureNetMode() error {
	body := map[string]string{
		"posMode": "net_mode",
	}
	_, err := t.doRequest(http.MethodPost, "/api/v5/account/set-position-mode", nil, body)
	return err
}

func (t *OKXTrader) getInstrument(symbol string) (*okxInstrument, error) {
	instID := toOKXInstrument(symbol)
	return t.getInstrumentByID(instID)
}

func (t *OKXTrader) getInstrumentByID(instID string) (*okxInstrument, error) {
	t.instrumentMutex.RLock()
	if instrument, ok := t.instrumentCache[instID]; ok {
		t.instrumentMutex.RUnlock()
		return instrument, nil
	}
	t.instrumentMutex.RUnlock()

	params := map[string]string{
		"instType": "SWAP",
		"instId":   instID,
	}

	data, err := t.doRequest(http.MethodGet, "/api/v5/public/instruments", params, nil)
	if err != nil {
		return nil, err
	}

	var instruments []struct {
		InstID string `json:"instId"`
		CtVal  string `json:"ctVal"`
		LotSz  string `json:"lotSz"`
		MinSz  string `json:"minSz"`
		TickSz string `json:"tickSz"`
	}
	if err := json.Unmarshal(data, &instruments); err != nil {
		return nil, fmt.Errorf("解析OKX合约信息失败: %w", err)
	}
	if len(instruments) == 0 {
		return nil, fmt.Errorf("未找到OKX合约信息: %s", instID)
	}

	inst := instruments[0]
	contractValue, err := strconv.ParseFloat(inst.CtVal, 64)
	if err != nil {
		return nil, fmt.Errorf("解析ctVal失败: %w", err)
	}
	lotSize, err := strconv.ParseFloat(inst.LotSz, 64)
	if err != nil {
		return nil, fmt.Errorf("解析lotSz失败: %w", err)
	}
	minSize, err := strconv.ParseFloat(inst.MinSz, 64)
	if err != nil {
		return nil, fmt.Errorf("解析minSz失败: %w", err)
	}
	tickSize, err := strconv.ParseFloat(inst.TickSz, 64)
	if err != nil {
		return nil, fmt.Errorf("解析tickSz失败: %w", err)
	}

	instrument := &okxInstrument{
		InstID:         inst.InstID,
		ContractValue:  contractValue,
		LotSize:        lotSize,
		MinSize:        minSize,
		TickSize:       tickSize,
		LotPrecision:   precisionFromStep(inst.LotSz),
		PricePrecision: precisionFromStep(inst.TickSz),
	}

	t.instrumentMutex.Lock()
	t.instrumentCache[instID] = instrument
	t.instrumentMutex.Unlock()

	return instrument, nil
}

func toOKXInstrument(symbol string) string {
	s := strings.ToUpper(symbol)
	if strings.Contains(s, "-") {
		return s
	}
	if strings.HasSuffix(s, "USDT") {
		base := strings.TrimSuffix(s, "USDT")
		return fmt.Sprintf("%s-USDT-SWAP", base)
	}
	return fmt.Sprintf("%s-USDT-SWAP", s)
}

func fromOKXInstrument(instID string) string {
	parts := strings.Split(instID, "-")
	if len(parts) >= 2 && strings.EqualFold(parts[1], "USDT") {
		return parts[0] + "USDT"
	}
	return strings.ReplaceAll(instID, "-", "")
}

func precisionFromStep(step string) int {
	if !strings.Contains(step, ".") {
		return 0
	}
	step = strings.TrimRight(step, "0")
	parts := strings.Split(step, ".")
	if len(parts) != 2 {
		return 0
	}
	return len(parts[1])
}

func formatWithPrecision(val float64, precision int) string {
	return strconv.FormatFloat(val, 'f', precision, 64)
}

func adjustToStep(value, step float64) float64 {
	if step <= 0 {
		return value
	}
	return math.Round(value/step) * step
}
