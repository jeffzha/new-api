package modelmarketplace

import (
	"math"

	"github.com/QuantumNous/new-api/pkg/agencycontract"
	"github.com/shopspring/decimal"
)

// Retail is a public direct-sale quote. It never contains account, agency or procurement terms.
type Retail struct {
	Status       string            `json:"status"`
	Multiplier   *float64          `json:"multiplier"`
	Source       string            `json:"source"`
	Version      string            `json:"version,omitempty"`
	Stale        bool              `json:"stale"`
	Currency     string            `json:"currency,omitempty"`
	ShowOriginal *bool             `json:"show_original_price,omitempty"`
	Rows         []RetailRow       `json:"display_rows,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	Units        map[string]string `json:"units,omitempty"`
}

type DisplayRow struct {
	When   map[string]any    `json:"when"`
	Prices map[string]string `json:"prices"`
}

type RetailRow struct {
	When     map[string]any    `json:"when"`
	Original map[string]string `json:"original_prices"`
	Sale     map[string]string `json:"sale_prices"`
}

var priceFields = map[string]struct{ label, unit string }{
	"input_per_million": {"输入", "百万 Token"}, "output_per_million": {"输出", "百万 Token"},
	"audio_input_per_million": {"音频输入", "百万 Token"}, "audio_output_per_million": {"音频输出", "百万 Token"},
	"cache_read_per_million": {"缓存读取", "百万 Token"}, "cache_write_per_million": {"缓存写入", "百万 Token"},
	"per_million_tokens": {"视频用量", "百万 Token"}, "per_image": {"生成图片", "张"}, "per_reference_image": {"参考图片", "张"},
	"per_second": {"时长", "秒"}, "per_reference_video_second": {"参考视频时长", "秒"},
	"per_output_credit": {"输出积分", "积分"}, "per_material_credit": {"素材积分", "积分"}, "per_request": {"调用", "次"},
}

// localRows covers simple list prices only. Never interpret an expression's fallback
// ratio, a provider-specific schedule or a material charge as a flat price.
func (p Price) localRows() []DisplayRow {
	c := p.Config
	if c == nil || c.BillingMode == "tiered_expr" || c.BillingExpr != "" || c.ProviderPricing != nil || len(c.BillingUsageSchema) > 0 || c.BillingMaterialPricing != nil || len(c.BillingPluginVariants) > 0 || c.ImageRatio != nil || c.AudioRatio != nil || c.AudioCompletionRatio != nil {
		return nil
	}
	for _, v := range []float64{c.ModelPrice, c.ModelRatio, c.CompletionRatio, p.RatioUSDPerMillion} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return nil
		}
	}
	amounts := map[string]string{}
	switch c.QuotaType {
	case 1:
		amounts["per_request"] = decimal.NewFromFloat(c.ModelPrice).String()
	case 0:
		if p.RatioUSDPerMillion <= 0 {
			return nil
		}
		input := decimal.NewFromFloat(c.ModelRatio).Mul(decimal.NewFromFloat(p.RatioUSDPerMillion))
		amounts["input_per_million"] = input.String()
		amounts["output_per_million"] = input.Mul(decimal.NewFromFloat(c.CompletionRatio)).String()
		for key, r := range map[string]*float64{"cache_read_per_million": c.CacheRatio, "cache_write_per_million": c.CreateCacheRatio} {
			if r != nil {
				if *r < 0 || math.IsNaN(*r) || math.IsInf(*r, 0) {
					return nil
				}
				amounts[key] = input.Mul(decimal.NewFromFloat(*r)).String()
			}
		}
	default:
		return nil
	}
	return []DisplayRow{{When: map[string]any{}, Prices: amounts}}
}

func (p Price) RetailQuote(kind string, bps int, source, version string, withRows bool) *Retail {
	missing := &Retail{Status: "unavailable", Source: source, Version: version, Stale: p.Stale}
	if bps <= 0 || bps > agencycontract.MaxCoefficientBPS {
		return missing
	}
	m := float64(bps) / 10000
	result := &Retail{Status: "active", Multiplier: &m, Source: source, Version: version, Stale: p.Stale}
	if !withRows {
		return result
	}
	if p.Status != "available" {
		return missing
	}
	rows := p.DisplayRows
	if p.Source == "gateway" {
		rows = p.localRows()
	}
	if len(rows) == 0 {
		return missing
	}
	result.Currency = p.Currency
	result.Labels = map[string]string{}
	result.Units = map[string]string{}
	factor := decimal.New(int64(bps), -4)
	show := false
	for _, row := range rows {
		if len(row.Prices) == 0 {
			return missing
		}
		sale := map[string]string{}
		for k, raw := range row.Prices {
			field, ok := priceFields[k]
			if !ok || len(raw) > 64 {
				return missing
			}
			d, err := decimal.NewFromString(raw)
			if err != nil || d.IsNegative() || d.Exponent() < -32 || d.Exponent() > 8 {
				return missing
			}
			if k == "per_second" {
				switch kind {
				case "speech2text":
					field.label = "语音识别时长"
				case "video":
					field.label = "生成视频时长"
				case "tts":
					field.label = "语音合成时长"
				case "audio":
					field.label = "音频时长"
				}
			}
			result.Labels[k], result.Units[k] = field.label, field.unit
			sale[k] = d.Mul(factor).String()
			show = show || bps < 10000 && d.IsPositive()
		}
		result.Rows = append(result.Rows, RetailRow{When: row.When, Original: row.Prices, Sale: sale})
	}
	result.ShowOriginal = &show
	return result
}
