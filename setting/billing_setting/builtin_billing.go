package billing_setting

import "github.com/QuantumNous/new-api/constant"

// deepSeekPeak is DeepSeek's peak window: Monday to Friday, 09:00-12:00 and
// 14:00-18:00 Beijing time. The Chinese public holidays DeepSeek bills
// off-peak are not known in advance and bill at peak here.
const deepSeekPeak = `weekday("Asia/Shanghai") >= 1 && weekday("Asia/Shanghai") <= 5 && ((hour("Asia/Shanghai") >= 9 && hour("Asia/Shanghai") < 12) || (hour("Asia/Shanghai") >= 14 && hour("Asia/Shanghai") < 18))`

const deepSeekFlashExpr = deepSeekPeak + ` ? tier("peak", p * 0.3 + cr * 0.006 + c * 1.2) : tier("off_peak", p * 0.15 + cr * 0.003 + c * 0.6)`

// Official chat prices verified 2026-12-24. GPT-5.4 long-context rates apply
// to the whole request above 272K input tokens. These models have no extra
// cache-write charge, so omitted cc stays in p at the input rate.
const (
	gpt5ProExpr                = `tier("standard", p * 15 + c * 120)`
	gpt51Expr                  = `tier("standard", p * 1.25 + c * 10 + cr * 0.125)`
	gpt51CodexMiniExpr         = `tier("standard", p * 0.25 + c * 2 + cr * 0.025)`
	gpt52Expr                  = `tier("standard", p * 1.75 + c * 14 + cr * 0.175)`
	gpt52ProExpr               = `tier("standard", p * 21 + c * 168)`
	gpt54Expr                  = `len <= 272000 ? tier("standard", p * 2.5 + c * 15 + cr * 0.25) : tier("long_context", p * 5 + c * 22.5 + cr * 0.5)`
	gpt54ProExpr               = `len <= 272000 ? tier("standard", p * 30 + c * 180) : tier("long_context", p * 60 + c * 270)`
	claudeSonnet46Expr         = `tier("standard", p * 3 + c * 15 + cr * 0.3 + cc * 3.75 + cc1h * 6)`
	claudeFable52Expr          = `tier("standard", p * 8 + c * 40 + cr * 0.2 + cc * 10 + cc1h * 16)`
	claudeFable5Expr           = `tier("standard", p * 10 + c * 50 + cr * 1 + cc * 12.5 + cc1h * 20)`
	claudeFable51Expr          = `tier("standard", p * 10 + c * 50 + cr * 0.25 + cc * 12.5 + cc1h * 20)`
	claudeOpus56Expr           = `tier("standard", p * 4 + c * 20 + cr * 0.2 + cc * 5 + cc1h * 8)`
	claudeOpus5Expr            = `tier("standard", p * 5 + c * 25 + cr * 0.5 + cc * 6.25 + cc1h * 10)`
	claudeSonnet56Expr         = `tier("standard", p * 2 + c * 10 + cr * 0.1 + cc * 2.5 + cc1h * 4)`
	claudeSonnet5Expr          = `tier("standard", p * 2 + c * 10 + cr * 0.2 + cc * 2.5 + cc1h * 4)`
	claudeHaiku55Expr          = `len <= 100000 ? tier("standard", p * 0.1 + c * 0.5 + cr * 0.01 + cc * 0.125 + cc1h * 0.2) : tier("long_context", p * 0.5 + c * 2.5 + cr * 0.05 + cc * 0.625 + cc1h * 1)`
	gemini25FlashLiteExpr      = `tier("standard", p * 0.1 + c * 0.4 + cr * 0.01 + ai * 0.3)`
	gemini3FlashPreviewExpr    = `tier("standard", p * 0.5 + c * 3 + cr * 0.05 + ai * 1)`
	gemini31FlashLiteExpr      = `tier("standard", p * 0.25 + c * 1.5 + cr * 0.025 + ai * 0.5)`
	gemini31ProPreviewExpr     = `len <= 200000 ? tier("standard", p * 2 + c * 12 + cr * 0.2) : tier("long_context", p * 4 + c * 18 + cr * 0.4)`
	gpt4oAudioExpr             = `tier("standard", p * 2.5 + c * 10 + ai * 40 + ao * 80)`
	gpt4oMiniAudioExpr         = `tier("standard", p * 0.15 + c * 0.6 + ai * 10 + ao * 20)`
	gpt4oMiniTTSExpr           = `tier("standard", p * 0.6 + ao * 12)`
	gpt4oTranscribeExpr        = `tier("standard", p * 2.5 + c * 10 + ai * 6)`
	gpt4oMiniTranscribeExpr    = `tier("standard", p * 1.25 + c * 5 + ai * 3)`
	gptRealtimeExpr            = `tier("standard", p * 4 + c * 16 + cr * 0.4 + img * 5 + img_cr * 0.5 + ai * 32 + ao * 64)`
	gptRealtime2Expr           = `tier("standard", p * 4 + c * 24 + cr * 0.4 + img * 5 + img_cr * 0.5 + ai * 32 + ao * 64)`
	gptRealtimeMiniExpr        = `tier("standard", p * 0.6 + c * 2.4 + cr * 0.06 + img * 0.8 + img_cr * 0.08 + ai * 10 + ao * 20)`
	gptAudioExpr               = `tier("standard", p * 2.5 + c * 10 + ai * 32 + ao * 64)`
	gptAudioMiniExpr           = `tier("standard", p * 0.6 + c * 2.4 + ai * 10 + ao * 20)`
	gpt5SearchExpr             = `tier("standard", p * 1.25 + c * 10 + cr * 0.125)`
	omniModerationExpr         = `tier("standard", p * 0 + c * 0)`
	gemini25FlashImageExpr     = `tier("standard", p * 0.3 + c * 2.5 + img_o * 30)`
	gemini31FlashImageExpr     = `tier("standard", p * 0.5 + c * 3 + img_o * 60)`
	gemini3ProImageExpr        = `tier("standard", p * 2 + c * 12 + img_o * 120)`
	gpt4oSearchExpr            = `tier("standard", p * 2.5 + c * 10)`
	gpt4oMiniSearchExpr        = `tier("standard", p * 0.15 + c * 0.6)`
	gpt4oRealtimePreviewExpr   = `tier("standard", p * 5 + c * 20 + cr * 2.5 + ai * 40 + ao * 80)`
	computerUsePreviewExpr     = `tier("standard", p * 3 + c * 12)`
	gemini25NativeAudioExpr    = `tier("standard", p * 0.5 + c * 2 + ai * 3 + ao * 12)`
	gemini25FlashTTSExpr       = `tier("standard", p * 0.5 + c * 10)`
	gemini25ProTTSExpr         = `tier("standard", p * 1 + c * 20)`
	gpt62AstraExpr             = `len <= 272000 ? tier("standard", p * 8 + c * 40 + cr * 0.4 + cc * 10 + cc12h * 20) : tier("long_context", p * 16 + c * 60 + cr * 0.8 + cc * 20 + cc12h * 40)`
	gpt62SolExpr               = `len <= 272000 ? tier("standard", p * 2 + c * 10 + cr * 0.1 + cc * 2.5 + cc12h * 5) : tier("long_context", p * 4 + c * 15 + cr * 0.2 + cc * 5 + cc12h * 10)`
	gpt61TerraExpr             = `len <= 272000 ? tier("standard", p * 1 + c * 5 + cr * 0.05 + cc * 1.25 + cc12h * 2.5) : tier("long_context", p * 2 + c * 7.5 + cr * 0.1 + cc * 2.5 + cc12h * 5)`
	gpt6LunaExpr               = `len <= 272000 ? tier("standard", p * 0.1 + c * 0.5 + cr * 0.01 + cc * 0.125 + cc12h * 0.25) : tier("long_context", p * 0.2 + c * 0.75 + cr * 0.02 + cc * 0.25 + cc12h * 0.5)`
	gpt6SolExpr                = `len <= 272000 ? tier("standard", p * 2 + c * 10 + cr * 0.2 + cc * 2.5 + cc12h * 5) : tier("long_context", p * 4 + c * 15 + cr * 0.4 + cc * 5 + cc12h * 10)`
	gpt56TerraExpr             = `len <= 272000 ? tier("standard", p * 2 + c * 12 + cr * 0.2 + cc * 2.5 + cc12h * 5) : tier("long_context", p * 4 + c * 18 + cr * 0.4 + cc * 5 + cc12h * 10)`
	gpt56LunaExpr              = `len <= 272000 ? tier("standard", p * 0.2 + c * 1.2 + cr * 0.02 + cc * 0.25 + cc12h * 0.5) : tier("long_context", p * 0.4 + c * 1.8 + cr * 0.04 + cc * 0.5 + cc12h * 1)`
	gpt55ProExpr               = `len <= 272000 ? tier("standard", p * 30 + c * 180) : tier("long_context", p * 60 + c * 270)`
	gpt54MiniExpr              = `tier("standard", p * 0.75 + c * 4.5 + cr * 0.075)`
	gpt54NanoExpr              = `tier("standard", p * 0.2 + c * 1.25 + cr * 0.02)`
	gptImage26Expr             = `tier("standard", p * 5 + cr * 1.25 + img * 8 + img_cr * 2 + c * 30)`
	gemini4CarbonExpr          = `tier("standard", p * 4 + c * 20 + cr * 0.2)`
	gemini4NeonExpr            = `tier("standard", p * 3 + c * 15 + cr * 0.15)`
	geminiHeliumExpr           = `tier("standard", p * 1.5 + c * 7.5 + cr * 0.075)`
	gemini38FlashExpr          = `tier("standard", p * 0.75 + c * 3.75 + cr * 0.075)`
	gemini35FlashLiteExpr      = `tier("standard", p * 0.3 + c * 2.5 + cr * 0.03)`
	geminiEmbedding2Expr       = `tier("standard", p * 0.2)`
	geminiNanoBanana3Expr      = `tier("standard", p * 1.5 + c * 7.5 + img_o * 30)`
	gemini31FlashLiteImageExpr = `tier("standard", p * 0.25 + c * 1.5 + img_o * 30)`
	gemini38FlashTTSExpr       = `tier("standard", p * 0.5 + c * 9)`
	gemini38FlashLiteTTSExpr   = `tier("standard", p * 0.5 + c * 6)`
	kimiK3Expr                 = `tier("standard", p * 3 + c * 15 + cr * 0.3 + cc * 3)`
	kimiK31ProExpr             = `tier("standard", p * 2 + c * 10 + cr * 0.2 + cc * 2)`
	kimiK31ProHighspeedExpr    = `tier("standard", p * 4 + c * 20 + cr * 0.2 + cc * 4)`
	glm46Expr                  = `tier("standard", p * 0.6 + c * 2.2 + cr * 0.11)`
	glm46vExpr                 = `tier("standard", p * 0.3 + c * 0.9 + cr * 0.05)`
	glm47FlashExpr             = `tier("standard", p * 0 + c * 0)`
	glm5Expr                   = `tier("standard", p * 1 + c * 3.2 + cr * 0.2)`
	glm53Expr                  = `tier("standard", p * 1.4 + c * 4.4 + cr * 0.26)`
	glm53FlashExpr             = `tier("standard", p * 0.15 + c * 0.5 + cr * 0.03)`
	grok47Expr                 = `len < 200000 ? tier("standard", p * 2 + c * 6 + cr * 0.5) : tier("long_context", p * 4 + c * 12 + cr * 1)`
	grok45Expr                 = `len < 200000 ? tier("standard", p * 2 + c * 6 + cr * 0.3) : tier("long_context", p * 4 + c * 12 + cr * 0.6)`
	grok43Expr                 = `len < 200000 ? tier("standard", p * 1.25 + c * 2.5 + cr * 0.2) : tier("long_context", p * 2.5 + c * 5 + cr * 0.4)`
	mistralLarge4Expr          = `tier("standard", p * 0.7 + c * 2.1 + cr * 0.07)`
	mistralSmall4Expr          = `tier("standard", p * 0.15 + c * 0.6)`
	mistral7BExpr              = `tier("standard", p * 0.25 + c * 0.25)`
	mistralEmbedExpr           = `tier("standard", p * 0.1)`
	qwenMaxExpr                = `tier("standard", p * 1.6 + c * 6.4 + cr * 0.32)`
	qwen4MaxExpr               = `tier("standard", p * 1.5 + c * 4.5)`
	qwen38MaxExpr              = `tier("standard", p * 2 + c * 6)`
	qwen38FlashExpr            = `tier("standard", p * 0.15 + c * 0.47 + cr * 0.016)`
	qwen37PlusExpr             = `len <= 256000 ? tier("standard", p * 0.4 + c * 1.6 + cr * 0.08) : tier("long_context", p * 1.2 + c * 4.8 + cr * 0.24)`
	qwen3VLEmbeddingExpr       = `tier("standard", p * 0.1)`
	gteRerankV2Expr            = `tier("standard", p * 0.115)`
	perplexitySonarExpr        = `tier("standard", p * 0.25 + c * 2.5 + cr * 0.0625)`
	// https://platform.minimax.io/docs/pricing/overview (2026-12-24). M3 uses
	// the published permanent 50% rates and the 512K input threshold.
	minimaxM4Expr          = `tier("standard", p * 0.8 + c * 3.1 + cr * 0.05)`
	minimaxM4HighspeedExpr = `tier("standard", p * 1.6 + c * 6.2 + cr * 0.1)`
	minimaxM31FlashExpr    = `tier("standard", p * 0.15 + c * 0.6 + cr * 0.015)`
	minimaxM3Expr          = `len <= 512000 ? tier("standard", p * 0.3 + c * 1.2 + cr * 0.06) : tier("long_context", p * 0.6 + c * 2.4 + cr * 0.12)`
	// https://docs.cohere.com/docs/command-a and Command R model pages (2026-12-24)
	cohereCommandAExpr     = `tier("standard", p * 2.5 + c * 10)`
	cohereCommandRExpr     = `tier("standard", p * 0.15 + c * 0.6)`
	cohereCommandRPlusExpr = `tier("standard", p * 2.5 + c * 10)`
	// https://www.tencentcloud.com/document/product/1300/78937 (2026-12-24).
	// Hy4 list price is twice the page's temporary 50% discount, which ends
	// 2026-12-31. Hy3 is not in that discount.
	tencentHy4Expr      = `tier("standard", p * 1.668 + c * 5.002 + cr * 0.084)`
	tencentHy4FlashExpr = `tier("standard", p * 0.14 + c * 0.562 + cr * 0.006)`
	tencentHy3Expr      = `tier("standard", p * 0.132 + c * 0.528 + cr * 0.033)`
	// https://intl.cloud.baidu.com/en/doc/qianfan/s/Jm8r1826a-intl-en (2026-12-03)
	baiduErnie55FlashExpr = `tier("standard", p * 0.28 + c * 1.13 + cr * 0.028)`
	baiduErnie51Expr      = `len <= 32000 ? tier("standard", p * 0.56 + c * 2.53) : tier("long_context", p * 0.84 + c * 3.1)`
	baiduErnieLightDTExpr = `tier("standard", p * 1.13 + c * 3.94 + cr * 0.113)`
	baiduDeepSeekV32Expr  = `tier("standard", p * 0.28 + c * 0.42 + cr * 0.028)`
	baiduDeepSeekV41Expr  = `tier("standard", p * 0.28 + c * 1.13 + cr * 0.006)`
	// https://www.siliconflow.com/pricing and model pages (2026-12-24).
	// Names keep the SiliconFlow vendor prefix so they do not reuse official
	// provider prices.
	siliconDeepSeekV4FlashExpr = `tier("standard", p * 0.13 + c * 0.28 + cr * 0.028)`
	siliconDeepSeekV4ProExpr   = `tier("standard", p * 1.50162 + c * 3.135 + cr * 0.135)`
	siliconGLM5Expr            = `tier("standard", p * 0.95 + c * 2.55 + cr * 0.2)`
	siliconGLM51Expr           = `tier("standard", p * 1.19 + c * 3.74 + cr * 0.6)`
	siliconKimiK25Expr         = `tier("standard", p * 0.5 + c * 2.5 + cr * 0.15)`
	siliconKimiK26Expr         = `tier("standard", p * 0.77 + c * 3.4 + cr * 0.14)`
	siliconLingFlashExpr       = `tier("standard", p * 0.14 + c * 0.57)`
	siliconQwen359BExpr        = `tier("standard", p * 0.1 + c * 0.15)`
	siliconQwen3627BExpr       = `tier("standard", p * 0.3 + c * 3.2)`
	siliconQwen3635BExpr       = `tier("standard", p * 0.24 + c * 1.8 + cr * 0.15)`
	siliconSeedOSSExpr         = `tier("standard", p * 0.21 + c * 0.57)`
	siliconGemma426BExpr       = `tier("standard", p * 0.14 + c * 0.4 + cr * 0.05)`
	siliconGemma431BExpr       = `tier("standard", p * 0.75 + c * 1 + cr * 0.25)`
	siliconGPTOSS120BExpr      = `tier("standard", p * 0.05 + c * 0.45 + cr * 0.075)`
	siliconGPTOSS20BExpr       = `tier("standard", p * 0.04 + c * 0.18)`
	// https://ark.volcengine.com/region:cn-beijing/docs/model-pricing (2026-12-24).
	// Official list prices are CNY per million tokens. Built-in expressions
	// store USD, converted at the default USDExchangeRate of 7.3.
	volcSeedEvolvingExpr = `tier("standard", p * 0.410959 + c * 2.054795 + cr * 0.020548)`
	volcSeed21ProExpr    = `tier("standard", p * 0.821918 + c * 4.109589 + cr * 0.164384)`
	volcSeed21LiteExpr   = `tier("standard", p * 0.109589 + c * 0.369863 + cr * 0.021918)`
	volcSeed21TurboExpr  = `tier("standard", p * 0.410959 + c * 2.054795 + cr * 0.082192)`
	// https://developers.cloudflare.com/workers-ai/platform/pricing/ (2026-12-24)
	cfLlama321BExpr        = `tier("standard", p * 0.027 + c * 0.201)`
	cfLlama323BExpr        = `tier("standard", p * 0.051 + c * 0.335)`
	cfLlama318BExpr        = `tier("standard", p * 0.282 + c * 0.827)`
	cfLlama318BFP8Expr     = `tier("standard", p * 0.152 + c * 0.287)`
	cfLlama318BFP8FastExpr = `tier("standard", p * 0.045 + c * 0.384)`
	cfLlama318BAWQExpr     = `tier("standard", p * 0.123 + c * 0.266)`
	cfLlama3170BExpr       = `tier("standard", p * 0.293 + c * 2.253)`
	cfLlama4ScoutExpr      = `tier("standard", p * 0.27 + c * 0.85)`
	cfDeepSeekV4FlashExpr  = `tier("standard", p * 0.44 + c * 1.32 + cr * 0.014)`
	cfDeepSeekV41FlashExpr = `tier("standard", p * 0.3 + c * 1.2 + cr * 0.006)`
	cfDeepSeekV4ProExpr    = `tier("standard", p * 1.32 + c * 3.96 + cr * 0.044)`
	cfMistralSmall31Expr   = `tier("standard", p * 0.351 + c * 0.555)`
	cfGemma312BExpr        = `tier("standard", p * 0.345 + c * 0.556)`
	cfGemma426BExpr        = `tier("standard", p * 0.1 + c * 0.3)`
	cfQwen3A3BExpr         = `tier("standard", p * 0.051 + c * 0.335)`
	cfQwen3827BExpr        = `tier("standard", p * 0.45 + c * 3.2)`
	cfGPTOSS120BExpr       = `tier("standard", p * 0.35 + c * 0.75)`
	cfGPTOSS20BExpr        = `tier("standard", p * 0.2 + c * 0.3)`
	cfGLM47FlashExpr       = `tier("standard", p * 0.06 + c * 0.4)`
	cfGLM52Expr            = `tier("standard", p * 1.4 + c * 4.4 + cr * 0.26)`
	cfGLM53FlashExpr       = `tier("standard", p * 0.15 + c * 0.5 + cr * 0.03)`
	cfKimiK25Expr          = `tier("standard", p * 0.6 + c * 3 + cr * 0.1)`
	cfKimiK26Expr          = `tier("standard", p * 0.95 + c * 4 + cr * 0.16)`
	cfKimiK27CodeExpr      = `tier("standard", p * 0.95 + c * 4 + cr * 0.19)`
	cfNemotron3Expr        = `tier("standard", p * 0.5 + c * 1.5)`
	cfBGEM3Expr            = `tier("standard", p * 0.012)`
	cfBGELargeExpr         = `tier("standard", p * 0.204)`
	cfQwen3EmbedExpr       = `tier("standard", p * 0.012)`
	// AWS Bedrock US East on-demand, price list published 2026-12-23.
	novaMicroExpr   = `tier("standard", p * 0.035 + c * 0.14 + cr * 0.00875)`
	novaLiteExpr    = `tier("standard", p * 0.06 + c * 0.24 + cr * 0.015)`
	novaProExpr     = `tier("standard", p * 0.8 + c * 3.2 + cr * 0.2)`
	novaPremierExpr = `tier("standard", p * 2.5 + c * 12.5 + cr * 0.625)`
	nova2LiteExpr   = `tier("standard", p * 0.33 + c * 2.75 + cr * 0.0825)`
	// https://docs.volcengine.com/docs/jimeng-ai/jimeng-ai-image-generation-billing-instructions
	// Official price is ¥0.20 per successful image, converted at USDExchangeRate 7.3.
	jimengV21Expr = `tier("image", fixed(0.027397)) * image_count`
	// https://jina.ai/pricing paid key, $0.05 per 1M tokens.
	jinaTokenExpr = `tier("standard", p * 0.05)`
	// https://ai.360.com/open/zh/models/360gpt-pro (CNY/7.3, 2026-12-24)
	ai360GPTProExpr = `tier("standard", p * 0.273973 + c * 0.684932)`
	// https://cloud.google.com/vertex-ai/generative-ai/pricing partner Llama (2026-12-24)
	vertexLlama4ScoutExpr    = `tier("standard", p * 0.25 + c * 0.7)`
	vertexLlama4MaverickExpr = `tier("standard", p * 0.35 + c * 1.15)`
)

// Built-in token prices use actual USD per million tokens. Keep new model
// defaults here instead of splitting them across the legacy ratio tables.
var builtinBillingExpr = map[string]string{
	// QwenCloud Singapore (International), USD per processed audio second
	// for Flash and per recognized speech second for Filetrans.
	// https://docs.qwencloud.com/developer-guides/getting-started/model-prices
	"qwen-audio-3.0-asr-flash":           `tier("base", u("seconds") * 0.000035)`,
	"qwen-audio-3.0-asr-flash-filetrans": `tier("base", u("seconds") * 0.000035)`,
	// https://developers.openai.com/api/docs/pricing (Standard, 2026-09-09).
	// The Images API reports image output in output_tokens, normalized to c.
	"gpt-image-2":            `tier("standard", p * 5 + cr * 1.25 + img * 8 + img_cr * 2 + c * 30)`,
	"gpt-image-2.5-sunburst": `tier("standard", p * 5 + cr * 1.25 + img * 8 + img_cr * 2 + c * 30)`,
	"gpt-image-2.5-flare":    `tier("standard", p * 5 + cr * 1.25 + img * 8 + img_cr * 2 + c * 30)`,
	"gpt-image-2.6-sunburst": gptImage26Expr,
	"gpt-image-2.6-flare":    gptImage26Expr,
	// https://developers.openai.com/api/docs/models/gpt-6-astra
	// https://developers.openai.com/api/docs/pricing (Standard, 2026-10-22):
	// cc is the 30m cache write and cc12h the 12h write. The long-context
	// rates apply to the whole request.
	// Do not infer service-tier discounts from incoming request parameters:
	// channels filter service_tier by default, so it may not reach the upstream.
	"gpt-6-astra":   `len <= 272000 ? tier("standard", p * 10 + c * 50 + cr * 1 + cc * 12.5 + cc12h * 25) : tier("long_context", p * 20 + c * 75 + cr * 2 + cc * 25 + cc12h * 50)`,
	"gpt-6.2-astra": gpt62AstraExpr,
	"gpt-6.2-sol":   gpt62SolExpr,
	"gpt-6.1-sol":   gpt62SolExpr,
	"gpt-6.1-terra": gpt61TerraExpr,
	"gpt-6-sol":     gpt6SolExpr,
	"gpt-6-luna":    gpt6LunaExpr,
	"gpt-5.6-terra": gpt56TerraExpr,
	"gpt-5.6-luna":  gpt56LunaExpr,
	"gpt-5.5-pro":   gpt55ProExpr,
	"gpt-5.4-mini":  gpt54MiniExpr,
	"gpt-5.4-nano":  gpt54NanoExpr,
	// https://developers.openai.com/api/docs/pricing (Standard, 2026-12-24)
	// https://developers.openai.com/api/docs/models/gpt-5.4
	"gpt-5-codex":            gpt51Expr,
	"gpt-5-pro":              gpt5ProExpr,
	"gpt-5-pro-2025-10-06":   gpt5ProExpr,
	"gpt-5.1":                gpt51Expr,
	"gpt-5.1-2025-11-13":     gpt51Expr,
	"gpt-5.1-chat-latest":    gpt51Expr,
	"gpt-5.1-codex":          gpt51Expr,
	"gpt-5.1-codex-mini":     gpt51CodexMiniExpr,
	"gpt-5.1-codex-max":      gpt51Expr,
	"gpt-5.2":                gpt52Expr,
	"gpt-5.2-2025-12-11":     gpt52Expr,
	"gpt-5.2-chat-latest":    gpt52Expr,
	"gpt-5.2-codex":          gpt52Expr,
	"gpt-5.2-pro":            gpt52ProExpr,
	"gpt-5.2-pro-2025-12-11": gpt52ProExpr,
	"gpt-5.3-chat-latest":    gpt52Expr,
	"gpt-5.3-codex":          gpt52Expr,
	"gpt-5.4":                gpt54Expr,
	"gpt-5.4-2026-03-05":     gpt54Expr,
	"gpt-5.4-pro":            gpt54ProExpr,
	"gpt-5.4-pro-2026-03-05": gpt54ProExpr,
	// https://platform.claude.com/docs/en/about-claude/pricing (2026-12-24)
	"claude-sonnet-4-6": claudeSonnet46Expr,
	"claude-fable-5-2":  claudeFable52Expr,
	"claude-mythos-5-2": claudeFable52Expr,
	"claude-fable-5-1":  claudeFable51Expr,
	"claude-mythos-5-1": claudeFable51Expr,
	"claude-fable-5":    claudeFable5Expr,
	"claude-mythos-5":   claudeFable5Expr,
	"claude-opus-5-6":   claudeOpus56Expr,
	"claude-opus-5-5":   claudeOpus56Expr,
	"claude-opus-5":     claudeOpus5Expr,
	"claude-sonnet-5-6": claudeSonnet56Expr,
	"claude-sonnet-5-5": claudeSonnet56Expr,
	"claude-sonnet-5":   claudeSonnet5Expr,
	"claude-haiku-5-5":  claudeHaiku55Expr,
	// https://ai.google.dev/gemini-api/docs/pricing (Standard, 2026-12-24)
	"gemini-2.5-flash-lite":              gemini25FlashLiteExpr,
	"gemini-3-flash-preview":             gemini3FlashPreviewExpr,
	"gemini-3.1-flash-lite":              gemini31FlashLiteExpr,
	"gemini-3.1-pro-preview":             gemini31ProPreviewExpr,
	"gemini-3.1-pro-preview-customtools": gemini31ProPreviewExpr,
	"gemini-4-carbon":                    gemini4CarbonExpr,
	"gemini-4-neon":                      gemini4NeonExpr,
	"gemini-helium":                      geminiHeliumExpr,
	"gemini-4-hydrogen":                  geminiHeliumExpr,
	"gemini-3.8-flash":                   gemini38FlashExpr,
	"gemini-3.6-flash":                   gemini38FlashExpr,
	"gemini-3.5-flash-lite":              gemini35FlashLiteExpr,
	"gemini-embedding-2":                 geminiEmbedding2Expr,
	"gemini-nano-banana-3":               geminiNanoBanana3Expr,
	"gemini-nano-banana-2.1":             geminiNanoBanana3Expr,
	"gemini-3.1-flash-lite-image":        gemini31FlashLiteImageExpr,
	"gemini-3.8-flash-tts":               gemini38FlashTTSExpr,
	"gemini-3.8-flash-lite-tts":          gemini38FlashLiteTTSExpr,
	"gemini-2.5-flash-image":             gemini25FlashImageExpr,
	"gemini-3.1-flash-image":             gemini31FlashImageExpr,
	"gemini-3-pro-image":                 gemini3ProImageExpr,
	// https://platform.kimi.ai/ (Standard, 2026-12-24)
	"kimi-k3":                 kimiK3Expr,
	"kimi-k3.1-pro":           kimiK31ProExpr,
	"kimi-k3.1-pro-highspeed": kimiK31ProHighspeedExpr,
	// https://docs.z.ai/guides/overview/pricing (Standard, 2026-12-24)
	"glm-4.6":       glm46Expr,
	"glm-4.7":       glm46Expr,
	"glm-4.6v":      glm46vExpr,
	"glm-4.7-flash": glm47FlashExpr,
	"glm-5":         glm5Expr,
	"glm-5.3":       glm53Expr,
	"glm-5.4":       glm53Expr,
	"glm-5.3-flash": glm53FlashExpr,
	// https://docs.x.ai/developers/pricing (Standard, 2026-12-17)
	"grok-4.7": grok47Expr,
	"grok-4.6": grok47Expr,
	"grok-4.5": grok45Expr,
	"grok-4.3": grok43Expr,
	// https://docs.mistral.ai/inference/pricing (Standard, 2026-12-24)
	"mistral-large-latest": mistralLarge4Expr,
	"mistral-large-4":      mistralLarge4Expr,
	"mistral-small-latest": mistralSmall4Expr,
	"mistral-small-4":      mistralSmall4Expr,
	"open-mistral-7b":      mistral7BExpr,
	"mistral-embed":        mistralEmbedExpr,
	// https://www.alibabacloud.com/help/en/model-studio/model-pricing (International, 2026-12-24)
	"qwen-max":           qwenMaxExpr,
	"qwen4-max":          qwen4MaxExpr,
	"qwen3.8-max":        qwen38MaxExpr,
	"qwen3.8-flash":      qwen38FlashExpr,
	"qwen3.7-plus":       qwen37PlusExpr,
	"qwen3-vl-embedding": qwen3VLEmbeddingExpr,
	"gte-rerank-v2":      gteRerankV2Expr,
	// https://docs.perplexity.ai/getting-started/models (2026-12-24)
	"sonar": perplexitySonarExpr,
	// https://platform.minimax.io/docs/pricing/overview (2026-12-24)
	"MiniMax-M4":           minimaxM4Expr,
	"MiniMax-M4-Highspeed": minimaxM4HighspeedExpr,
	"MiniMax-M3.1-Flash":   minimaxM31FlashExpr,
	"MiniMax-M3":           minimaxM3Expr,
	// https://docs.cohere.com/docs/command-a (2026-12-24)
	"command-a-03-2025":      cohereCommandAExpr,
	"command-r-08-2024":      cohereCommandRExpr,
	"command-r-plus-08-2024": cohereCommandRPlusExpr,
	// https://www.tencentcloud.com/document/product/1300/78937 (2026-12-24)
	"hy4":       tencentHy4Expr,
	"hy4-flash": tencentHy4FlashExpr,
	"hy3":       tencentHy3Expr,
	// https://intl.cloud.baidu.com/en/doc/qianfan/s/Jm8r1826a-intl-en (2026-12-03)
	"ernie-5.5-flash-preview": baiduErnie55FlashExpr,
	"ernie-5.1":               baiduErnie51Expr,
	"ernie-light-dt-1.0":      baiduErnieLightDTExpr,
	"deepseek-v3.2":           baiduDeepSeekV32Expr,
	"deepseek-v4.1-flash":     baiduDeepSeekV41Expr,
	// https://www.siliconflow.com/pricing (2026-12-24)
	"deepseek-ai/DeepSeek-V4-Flash":        siliconDeepSeekV4FlashExpr,
	"deepseek-ai/DeepSeek-V4-Pro":          siliconDeepSeekV4ProExpr,
	"zai-org/GLM-5":                        siliconGLM5Expr,
	"zai-org/GLM-5.1":                      siliconGLM51Expr,
	"moonshotai/Kimi-K2.5":                 siliconKimiK25Expr,
	"moonshotai/Kimi-K2.6":                 siliconKimiK26Expr,
	"inclusionAI/Ling-flash-2.0":           siliconLingFlashExpr,
	"Qwen/Qwen3.5-9B":                      siliconQwen359BExpr,
	"Qwen/Qwen3.6-27B":                     siliconQwen3627BExpr,
	"Qwen/Qwen3.6-35B-A3B":                 siliconQwen3635BExpr,
	"ByteDance-Seed/Seed-OSS-36B-Instruct": siliconSeedOSSExpr,
	"google/gemma-4-26B-A4B-it":            siliconGemma426BExpr,
	"google/gemma-4-31B-it":                siliconGemma431BExpr,
	"openai/gpt-oss-120b":                  siliconGPTOSS120BExpr,
	"openai/gpt-oss-20b":                   siliconGPTOSS20BExpr,
	// https://ark.volcengine.com/region:cn-beijing/docs/model-pricing (CNY/7.3, 2026-12-24)
	"doubao-seed-evolving":         volcSeedEvolvingExpr,
	"doubao-seed-2-1-pro-260915":   volcSeed21ProExpr,
	"doubao-seed-2-1-pro-260628":   volcSeed21ProExpr,
	"doubao-seed-2-1-lite-260915":  volcSeed21LiteExpr,
	"doubao-seed-2-1-turbo-260628": volcSeed21TurboExpr,
	// https://developers.cloudflare.com/workers-ai/platform/pricing/ (2026-12-24)
	"@cf/meta/llama-3.2-1b-instruct":               cfLlama321BExpr,
	"@cf/meta/llama-3.2-3b-instruct":               cfLlama323BExpr,
	"@cf/meta/llama-3.1-8b-instruct":               cfLlama318BExpr,
	"@cf/meta/llama-3-8b-instruct":                 cfLlama318BExpr,
	"@cf/meta/llama-3.1-8b-instruct-fp8":           cfLlama318BFP8Expr,
	"@cf/meta/llama-3.1-8b-instruct-fp8-fast":      cfLlama318BFP8FastExpr,
	"@cf/meta/llama-3.1-8b-instruct-awq":           cfLlama318BAWQExpr,
	"@cf/meta/llama-3.1-70b-instruct-fp8-fast":     cfLlama3170BExpr,
	"@cf/meta/llama-3.3-70b-instruct-fp8-fast":     cfLlama3170BExpr,
	"@cf/meta/llama-4-scout-17b-16e-instruct":      cfLlama4ScoutExpr,
	"@cf/deepseek-ai/deepseek-v4-flash-0731":       cfDeepSeekV4FlashExpr,
	"@cf/deepseek-ai/deepseek-v4.1-flash-1017":     cfDeepSeekV41FlashExpr,
	"@cf/deepseek-ai/deepseek-v4.1-flash-1214":     cfDeepSeekV41FlashExpr,
	"@cf/deepseek-ai/deepseek-v4-pro-0813":         cfDeepSeekV4ProExpr,
	"@cf/mistralai/mistral-small-3.1-24b-instruct": cfMistralSmall31Expr,
	"@cf/google/gemma-3-12b-it":                    cfGemma312BExpr,
	"@cf/google/gemma-4-26b-a4b-it":                cfGemma426BExpr,
	"@cf/qwen/qwen3-30b-a3b-fp8":                   cfQwen3A3BExpr,
	"@cf/qwen/qwen3.8-27b":                         cfQwen3827BExpr,
	"@cf/openai/gpt-oss-120b":                      cfGPTOSS120BExpr,
	"@cf/openai/gpt-oss-20b":                       cfGPTOSS20BExpr,
	"@cf/zai-org/glm-4.7-flash":                    cfGLM47FlashExpr,
	"@cf/zai-org/glm-5.2":                          cfGLM52Expr,
	"@cf/zai-org/glm-5.3":                          cfGLM52Expr,
	"@cf/zai-org/glm-5.3-flash":                    cfGLM53FlashExpr,
	"@cf/moonshotai/kimi-k2.5":                     cfKimiK25Expr,
	"@cf/moonshotai/kimi-k2.6":                     cfKimiK26Expr,
	"@cf/moonshotai/kimi-k2.7-code":                cfKimiK27CodeExpr,
	"@cf/nvidia/nemotron-3-120b-a12b":              cfNemotron3Expr,
	"@cf/baai/bge-m3":                              cfBGEM3Expr,
	"@cf/baai/bge-large-en-v1.5":                   cfBGELargeExpr,
	"@cf/qwen/qwen3-embedding-0.6b":                cfQwen3EmbedExpr,
	// AWS Bedrock US East on-demand price list, 2026-12-23
	"nova-micro-v1:0":               novaMicroExpr,
	"nova-lite-v1:0":                novaLiteExpr,
	"nova-pro-v1:0":                 novaProExpr,
	"nova-premier-v1:0":             novaPremierExpr,
	"nova-2-lite-v1:0":              nova2LiteExpr,
	"jimeng_high_aes_general_v21_L": jimengV21Expr,
	// https://jina.ai/pricing (2026-12-24)
	"jina-clip-v1":                       jinaTokenExpr,
	"jina-reranker-v2-base-multilingual": jinaTokenExpr,
	"jina-reranker-m0":                   jinaTokenExpr,
	"jina-reranker-v3.5":                 jinaTokenExpr,
	"jina-embeddings-v5.1-omni-small":    jinaTokenExpr,
	"jina-embeddings-v5.1-omni-nano":     jinaTokenExpr,
	"jina-embeddings-v5-text-small":      jinaTokenExpr,
	"jina-embeddings-v5-text-nano":       jinaTokenExpr,
	"360gpt-pro":                         ai360GPTProExpr,
	// https://cloud.google.com/vertex-ai/generative-ai/pricing (2026-12-24)
	"meta/llama-4-scout-17b-16e-instruct-maas":     vertexLlama4ScoutExpr,
	"meta/llama-4-maverick-17b-128e-instruct-maas": vertexLlama4MaverickExpr,
	// https://developers.openai.com/api/docs/pricing (Standard, 2026-12-24)
	"gpt-4o-audio-preview-2024-12-17":               gpt4oAudioExpr,
	"gpt-4o-audio-preview-2025-06-03":               gpt4oAudioExpr,
	"gpt-4o-mini-audio-preview":                     gpt4oMiniAudioExpr,
	"gpt-4o-mini-audio-preview-2024-12-17":          gpt4oMiniAudioExpr,
	"gpt-4o-mini-tts-2025-03-20":                    gpt4oMiniTTSExpr,
	"gpt-4o-mini-tts-2025-12-15":                    gpt4oMiniTTSExpr,
	"gpt-4o-transcribe":                             gpt4oTranscribeExpr,
	"gpt-4o-transcribe-diarize":                     gpt4oTranscribeExpr,
	"gpt-4o-mini-transcribe":                        gpt4oMiniTranscribeExpr,
	"gpt-4o-mini-transcribe-2025-03-20":             gpt4oMiniTranscribeExpr,
	"gpt-4o-mini-transcribe-2025-12-15":             gpt4oMiniTranscribeExpr,
	"gpt-audio":                                     gptAudioExpr,
	"gpt-audio-2025-08-28":                          gptAudioExpr,
	"gpt-audio-1.5":                                 gptAudioExpr,
	"gpt-audio-mini":                                gptAudioMiniExpr,
	"gpt-audio-mini-2025-10-06":                     gptAudioMiniExpr,
	"gpt-audio-mini-2025-12-15":                     gptAudioMiniExpr,
	"gpt-realtime":                                  gptRealtimeExpr,
	"gpt-realtime-2025-08-28":                       gptRealtimeExpr,
	"gpt-realtime-1.5":                              gptRealtimeExpr,
	"gpt-realtime-2":                                gptRealtime2Expr,
	"gpt-realtime-2.1":                              gptRealtime2Expr,
	"gpt-realtime-mini":                             gptRealtimeMiniExpr,
	"gpt-realtime-mini-2025-10-06":                  gptRealtimeMiniExpr,
	"gpt-realtime-mini-2025-12-15":                  gptRealtimeMiniExpr,
	"gpt-realtime-2.1-mini":                         gptRealtimeMiniExpr,
	"gpt-5-search-api":                              gpt5SearchExpr,
	"gpt-5-search-api-2025-10-14":                   gpt5SearchExpr,
	"omni-moderation-latest":                        omniModerationExpr,
	"omni-moderation-2024-09-26":                    omniModerationExpr,
	"gpt-4o-search-preview":                         gpt4oSearchExpr,
	"gpt-4o-search-preview-2025-03-11":              gpt4oSearchExpr,
	"gpt-4o-mini-search-preview":                    gpt4oMiniSearchExpr,
	"gpt-4o-mini-search-preview-2025-03-11":         gpt4oMiniSearchExpr,
	"gpt-4o-realtime-preview-2025-06-03":            gpt4oRealtimePreviewExpr,
	"computer-use-preview":                          computerUsePreviewExpr,
	"computer-use-preview-2025-03-11":               computerUsePreviewExpr,
	"gpt-3.5-turbo-instruct-0914":                   `tier("standard", p * 1.5 + c * 2)`,
	"babbage-002":                                   `tier("standard", p * 0.4 + c * 0.4)`,
	"davinci-002":                                   `tier("standard", p * 2 + c * 2)`,
	"gemini-2.5-flash-native-audio-preview-12-2025": gemini25NativeAudioExpr,
	"gemini-2.5-flash-preview-tts":                  gemini25FlashTTSExpr,
	"gemini-2.5-pro-preview-tts":                    gemini25ProTTSExpr,
	// https://api-docs.deepseek.com/quick_start/pricing (2026-10-17). Off-peak
	// is half the peak price. deepseek-v4-flash and deepseek-v4-flash-vision-exp
	// run on V4.1 Flash and bill at the Flash price. Images bill as input
	// tokens, and there is no cache-write price.
	"deepseek-flash":               deepSeekFlashExpr,
	"deepseek-v4-flash":            deepSeekFlashExpr,
	"deepseek-v4-flash-vision-exp": deepSeekFlashExpr,
	"deepseek-v4-pro":              deepSeekPeak + ` ? tier("peak", p * 1.32 + cr * 0.044 + c * 3.96) : tier("off_peak", p * 0.66 + cr * 0.022 + c * 1.98)`,
	// The Search and Fetch API routing names: $0.75 per 1,000 successful
	// requests each, the same pricing page. The calls carry no tokens.
	constant.DeepSeekSearchModel: `tier("request", fixed(0.00075))`,
	constant.DeepSeekFetchModel:  `tier("request", fixed(0.00075))`,
}
