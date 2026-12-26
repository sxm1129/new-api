package constant

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetChannelBaseURLIsBoundsSafe(t *testing.T) {
	assert.Empty(t, GetChannelBaseURL(ChannelTypeTaskPlugin))
	assert.Empty(t, GetChannelBaseURL(9999))
}

func TestFastGPTDefaultBaseURLUsesCurrentCloudAPI(t *testing.T) {
	assert.Equal(t, "https://cloud.fastgpt.io/api", GetChannelBaseURL(ChannelTypeFastGPT))
}

func TestMidjourneyDefaultBaseURLIsEmpty(t *testing.T) {
	assert.Empty(t, GetChannelBaseURL(ChannelTypeMidjourney))
	assert.Empty(t, GetChannelBaseURL(ChannelTypeMidjourneyPlus))
}
