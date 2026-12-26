package middleware

import (
	"net/http"
	"runtime/debug"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

const panicClientMessage = "Internal server error"

func RelayPanicRecover() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if err := recover(); err != nil {
				common.SysLog(common.LogText("panic detected: %v", err))
				common.SysLog(common.LogText("stacktrace from panic: %s", string(debug.Stack())))
				writePanicResponse(c)
				c.Abort()
			}
		}()
		c.Next()
	}
}

// PanicRecover is the server-wide panic recovery. Gin logs the panic stack
// through common.ErrorLogWriter so it reaches the current log file.
func PanicRecover() gin.HandlerFunc {
	return gin.CustomRecoveryWithWriter(common.ErrorLogWriter, func(c *gin.Context, err any) {
		common.SysLog(common.LogText("panic detected: %v", err))
		writePanicResponse(c)
		c.Abort()
	})
}

func writePanicResponse(c *gin.Context) {
	if c.Writer != nil && c.Writer.Written() {
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{
		"error": gin.H{
			"message": panicClientMessage,
			"type":    "new_api_panic",
		},
	})
}
