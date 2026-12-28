package xinference

// Self-hosted Xinference servers expose the models the operator launched.
// Fill Related Models stays empty so administrators fetch the live catalog
// instead of placeholder reranker IDs that are usually absent and unpriced.
var ModelList = []string{}

var ChannelName = "xinference"
