package ollama

// Local Ollama installs serve whatever models the operator pulled. Fill Related
// Models stays empty so administrators fetch the live catalog instead of a
// placeholder ID that is usually absent and unpriced.
var ModelList = []string{}

var ChannelName = "ollama"
