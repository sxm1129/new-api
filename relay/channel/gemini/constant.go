package gemini

var ModelList = []string{
	// current Gemini API models, verified against the 2026-12 models and pricing pages
	"gemini-4-carbon", "gemini-4-neon", "gemini-helium", "gemini-4-hydrogen",
	"gemini-3.8-flash", "gemini-3.6-flash", "gemini-3.5-flash-lite", "gemini-3.1-flash-lite",
	"gemini-3.1-pro-preview", "gemini-3.1-pro-preview-customtools", "gemini-3-flash-preview",
	"gemini-2.5-flash-lite",
	"gemini-2.5-flash-image", "gemini-3-pro-image", "gemini-3.1-flash-image",
	"gemini-3.1-flash-lite-image", "gemini-nano-banana-3", "gemini-nano-banana-2.1",
	"gemini-embedding-001", "gemini-embedding-2",
}

var SafetySettingList = []string{
	"HARM_CATEGORY_HARASSMENT",
	"HARM_CATEGORY_HATE_SPEECH",
	"HARM_CATEGORY_SEXUALLY_EXPLICIT",
	"HARM_CATEGORY_DANGEROUS_CONTENT",
	//"HARM_CATEGORY_CIVIC_INTEGRITY", This item is deprecated!
}

var ChannelName = "google gemini"
