package openai

import (
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func OpenaiRealtimeHandler(c *gin.Context, info *relaycommon.RelayInfo) (*types.NewAPIError, *dto.RealtimeUsage) {
	if info == nil || info.ClientWs == nil || info.TargetWs == nil {
		return types.NewError(fmt.Errorf("invalid websocket connection"), types.ErrorCodeBadResponse), nil
	}

	info.IsStream = true
	clientConn := info.ClientWs
	targetConn := info.TargetWs

	clientClosed := make(chan struct{})
	targetClosed := make(chan struct{})
	sendChan := make(chan []byte, 100)
	receiveChan := make(chan []byte, 100)
	errChan := make(chan error, 2)

	usage := &dto.RealtimeUsage{}
	localUsage := &dto.RealtimeUsage{}
	sumUsage := &dto.RealtimeUsage{}
	var usageMu sync.Mutex

	// The request plugins answer the client and cancel upstream responses
	// from either reader, so each socket takes one writer at a time.
	var clientWriteMu, targetWriteMu sync.Mutex
	writeClient := func(message []byte) error {
		clientWriteMu.Lock()
		defer clientWriteMu.Unlock()
		return helper.WssString(c, clientConn, string(message))
	}
	writeTarget := func(message []byte) error {
		targetWriteMu.Lock()
		defer targetWriteMu.Unlock()
		return helper.WssString(c, targetConn, string(message))
	}
	// clientGotFrame is set only after a frame is written to the client.
	// ServerEvent drops some events and the write can fail; either leaves
	// the first-response time unset.
	var clientGotFrame atomic.Bool
	var clientFrames atomic.Uint64
	var clientWriteFailed atomic.Bool
	plugins := requestplugin.NewRealtime(c, info, func(message []byte) {
		if err := writeClient(message); err != nil {
			clientWriteFailed.Store(true)
			select {
			case errChan <- fmt.Errorf("error writing to client: %v", err):
			default:
			}
			return
		}
		clientGotFrame.Store(true)
		clientFrames.Add(1)
	}, func(message []byte) {
		if err := writeTarget(message); err != nil {
			select {
			case errChan <- fmt.Errorf("error writing to target: %v", err):
			default:
			}
		}
	})
	if plugins != nil {
		// The consume log reads what the plugins did once the session ends.
		defer plugins.Close(info)
	}

	gopool.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				errChan <- fmt.Errorf("panic in client reader: %v", r)
			}
		}()
		for {
			select {
			case <-c.Done():
				return
			default:
				_, message, err := clientConn.ReadMessage()
				if err != nil {
					if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
						errChan <- fmt.Errorf("error reading from client: %v", err)
					}
					close(clientClosed)
					return
				}

				realtimeEvent := &dto.RealtimeEvent{}
				err = common.Unmarshal(message, realtimeEvent)
				if err != nil {
					errChan <- fmt.Errorf("error unmarshalling message: %v", err)
					return
				}
				if plugins != nil {
					patched, dropped := plugins.ClientEvent(realtimeEvent.Type, message)
					if dropped {
						continue
					}
					if patched != nil {
						message, realtimeEvent = patched, &dto.RealtimeEvent{}
						if err = common.Unmarshal(message, realtimeEvent); err != nil {
							errChan <- fmt.Errorf("error unmarshalling message: %v", err)
							return
						}
					}
				}

				if realtimeEvent.Type == dto.RealtimeEventTypeSessionUpdate {
					if realtimeEvent.Session != nil {
						if realtimeEvent.Session.Tools != nil {
							info.RealtimeTools = realtimeEvent.Session.Tools
						}
					}
				}

				textToken, audioToken, err := service.CountTokenRealtime(info, *realtimeEvent, info.UpstreamModelName)
				if err != nil {
					errChan <- fmt.Errorf("error counting text token: %v", err)
					return
				}
				logger.LogInfo(c, common.LogText("type: %s, textToken: %d, audioToken: %d", realtimeEvent.Type, textToken, audioToken))
				err = writeTarget(message)
				if err != nil {
					errChan <- fmt.Errorf("error writing to target: %v", err)
					return
				}
				usageMu.Lock()
				localUsage.TotalTokens += textToken + audioToken
				localUsage.InputTokens += textToken + audioToken
				localUsage.InputTokenDetails.TextTokens += textToken
				localUsage.InputTokenDetails.AudioTokens += audioToken
				usageMu.Unlock()

				select {
				case sendChan <- message:
				default:
				}
			}
		}
	})

	gopool.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				errChan <- fmt.Errorf("panic in target reader: %v", r)
			}
		}()
		for {
			select {
			case <-c.Done():
				return
			default:
				_, message, err := targetConn.ReadMessage()
				if err != nil {
					if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
						errChan <- fmt.Errorf("error reading from target: %v", err)
					}
					close(targetClosed)
					return
				}
				realtimeEvent := &dto.RealtimeEvent{}
				err = common.Unmarshal(message, realtimeEvent)
				if err != nil {
					errChan <- fmt.Errorf("error unmarshalling message: %v", err)
					return
				}

				// Stage usage until the frame is on the client socket. A failed
				// write must not reach sumUsage, or the session settles it.
				var commitDone *dto.RealtimeUsage
				var commitLocal *dto.RealtimeUsage
				pendingOutputText := 0
				pendingOutputAudio := 0
				if realtimeEvent.Type == dto.RealtimeEventTypeResponseDone {
					var realtimeUsage *dto.RealtimeUsage
					if realtimeEvent.Response != nil {
						realtimeUsage = realtimeEvent.Response.Usage
					}
					upstreamUsage := false
					if realtimeUsage != nil {
						if realtimeUsage.TotalTokens == 0 {
							detail := realtimeUsage.InputTokens + realtimeUsage.OutputTokens
							parts := realtimeUsage.InputTokenDetails.TextTokens + realtimeUsage.InputTokenDetails.AudioTokens + realtimeUsage.InputTokenDetails.ImageTokens +
								realtimeUsage.OutputTokenDetails.TextTokens + realtimeUsage.OutputTokenDetails.AudioTokens + realtimeUsage.OutputTokenDetails.ImageTokens
							if parts > detail {
								detail = parts
							}
							realtimeUsage.TotalTokens = detail
						}
						upstreamUsage = realtimeUsage.TotalTokens != 0 || realtimeUsage.InputTokens != 0 || realtimeUsage.OutputTokens != 0
					}
					if upstreamUsage {
						commitDone = &dto.RealtimeUsage{
							TotalTokens:        realtimeUsage.TotalTokens,
							InputTokens:        realtimeUsage.InputTokens,
							OutputTokens:       realtimeUsage.OutputTokens,
							InputTokenDetails:  realtimeUsage.InputTokenDetails.Clone(),
							OutputTokenDetails: realtimeUsage.OutputTokenDetails,
						}
					} else {
						textToken, audioToken, countErr := service.CountTokenRealtime(info, *realtimeEvent, info.UpstreamModelName)
						if countErr != nil {
							errChan <- fmt.Errorf("error counting text token: %v", countErr)
							return
						}
						logger.LogInfo(c, common.LogText("type: %s, textToken: %d, audioToken: %d", realtimeEvent.Type, textToken, audioToken))
						usageMu.Lock()
						staged := *localUsage
						usageMu.Unlock()
						staged.TotalTokens += textToken + audioToken
						staged.InputTokens += textToken + audioToken
						staged.InputTokenDetails.TextTokens += textToken
						staged.InputTokenDetails.AudioTokens += audioToken
						commitLocal = &staged
					}
				} else if realtimeEvent.Type == dto.RealtimeEventTypeSessionUpdated || realtimeEvent.Type == dto.RealtimeEventTypeSessionCreated {
					realtimeSession := realtimeEvent.Session
					if realtimeSession != nil {
						info.InputAudioFormat = common.GetStringIfEmpty(realtimeSession.InputAudioFormat, info.InputAudioFormat)
						info.OutputAudioFormat = common.GetStringIfEmpty(realtimeSession.OutputAudioFormat, info.OutputAudioFormat)
					}
				} else {
					textToken, audioToken, countErr := service.CountTokenRealtime(info, *realtimeEvent, info.UpstreamModelName)
					if countErr != nil {
						errChan <- fmt.Errorf("error counting text token: %v", countErr)
						return
					}
					logger.LogInfo(c, common.LogText("type: %s, textToken: %d, audioToken: %d", realtimeEvent.Type, textToken, audioToken))
					pendingOutputText = textToken
					pendingOutputAudio = audioToken
				}

				// Refuse a new usage frame before it reaches the client when nothing
				// billable has been delivered yet. Audio and transcript deltas
				// already on the socket stay billable: commit that usage and
				// stop, so the session is settled instead of refunded.
				if commitDone != nil || commitLocal != nil {
					usageMu.Lock()
					projected := *sumUsage
					projected.InputTokenDetails = sumUsage.InputTokenDetails.Clone()
					if commitDone != nil {
						if _, err = preConsumeUsage(commitDone, &projected); err != nil {
							usageMu.Unlock()
							errChan <- fmt.Errorf("error consume usage: %v", err)
							return
						}
					}
					if commitLocal != nil {
						if _, err = preConsumeUsage(commitLocal, &projected); err != nil {
							usageMu.Unlock()
							errChan <- fmt.Errorf("error consume usage: %v", err)
							return
						}
					}
					if quotaErr := service.RealtimeWalletQuotaExceeded(c, info, &projected); quotaErr != nil {
						deliveredBillable := sumUsage.TotalTokens > 0 || localUsage.TotalTokens > 0
						// Official response.done usage is not on the socket yet.
						// Keep tokens from frames already written and do not add
						// this frame. An empty done only finalizes those tokens,
						// so it may still be forwarded below.
						if !deliveredBillable || commitDone != nil {
							usageMu.Unlock()
							errChan <- quotaErr
							return
						}
					}
					usageMu.Unlock()
				}

				delivered := false
				if plugins != nil {
					before := clientFrames.Load()
					var responseUsage *dto.RealtimeUsage
					if realtimeEvent.Response != nil {
						responseUsage = realtimeEvent.Response.Usage
					}
					plugins.ServerEvent(realtimeEvent.Type, message, responseUsage, 0)
					delivered = clientFrames.Load() != before
				} else if err = writeClient(message); err != nil {
					errChan <- fmt.Errorf("error writing to client: %v", err)
					return
				} else {
					delivered = true
					clientGotFrame.Store(true)
				}
				if !delivered {
					if clientWriteFailed.Load() {
						return
					}
					select {
					case receiveChan <- message:
					default:
					}
					continue
				}
				info.SetFirstResponseTime()
				usageMu.Lock()
				if commitDone != nil {
					if _, err = preConsumeUsage(commitDone, sumUsage); err != nil {
						usageMu.Unlock()
						errChan <- fmt.Errorf("error consume usage: %v", err)
						return
					}
					usage = &dto.RealtimeUsage{}
					localUsage = &dto.RealtimeUsage{}
				}
				if commitLocal != nil {
					info.IsFirstRequest = false
					if _, err = preConsumeUsage(commitLocal, sumUsage); err != nil {
						usageMu.Unlock()
						errChan <- fmt.Errorf("error consume usage: %v", err)
						return
					}
					localUsage = &dto.RealtimeUsage{}
				}
				if pendingOutputText != 0 || pendingOutputAudio != 0 {
					localUsage.TotalTokens += pendingOutputText + pendingOutputAudio
					localUsage.OutputTokens += pendingOutputText + pendingOutputAudio
					localUsage.OutputTokenDetails.TextTokens += pendingOutputText
					localUsage.OutputTokenDetails.AudioTokens += pendingOutputAudio
				}
				if commitDone != nil || commitLocal != nil {
					logger.LogInfo(c, common.LogText("realtime streaming sumUsage: %v", sumUsage))
					logger.LogInfo(c, common.LogText("realtime streaming localUsage: %v", localUsage))
				}
				usageMu.Unlock()

				select {
				case receiveChan <- message:
				default:
				}
			}
		}
	})

	var sessionErr error
	select {
	case <-clientClosed:
	case <-targetClosed:
	case err := <-errChan:
		sessionErr = err
	case <-c.Done():
	}
	// A clean close can also cancel the request context. A socket error still
	// wins; a close without one is a completed session and is settled once.
	select {
	case err := <-errChan:
		sessionErr = err
	default:
	}
	socketClosed := false
	select {
	case <-clientClosed:
		socketClosed = true
	default:
	}
	select {
	case <-targetClosed:
		socketClosed = true
	default:
	}

	// Client input can be counted after it reaches upstream. That usage is
	// settled only once a server frame has been written back. Otherwise an
	// error return refunds the pre-consume (unless commit state is unknown).
	if !clientGotFrame.Load() && !info.RealtimeCommitUnknown {
		if sessionErr == nil {
			sessionErr = fmt.Errorf("realtime response was not delivered")
			if c.Request != nil {
				if err := c.Request.Context().Err(); err != nil {
					sessionErr = err
				}
			}
		}
		logger.LogError(c, common.LogText("realtime error: %s", sessionErr.Error()))
		return types.NewError(sessionErr, types.ErrorCodeBadResponse), nil
	}

	usageMu.Lock()
	if usage.TotalTokens != 0 {
		_, _ = preConsumeUsage(usage, sumUsage)
	}
	if localUsage.TotalTokens != 0 {
		_, _ = preConsumeUsage(localUsage, sumUsage)
	}
	settledUsage := *sumUsage
	settledUsage.InputTokenDetails = sumUsage.InputTokenDetails.Clone()
	usageMu.Unlock()

	// Events already forwarded to the client are settled once. An error return
	// would skip settlement and refund the pre-consume. Return a copy so a
	// reader that is still exiting cannot change the settled totals.
	if settledUsage.TotalTokens > 0 || info.RealtimeCommitUnknown {
		return nil, &settledUsage
	}
	if sessionErr != nil || !socketClosed {
		if sessionErr == nil {
			sessionErr = fmt.Errorf("realtime request canceled")
			if c.Request != nil {
				if err := c.Request.Context().Err(); err != nil {
					sessionErr = err
				}
			}
		}
		logger.LogError(c, common.LogText("realtime error: %s", sessionErr.Error()))
		return types.NewError(sessionErr, types.ErrorCodeBadResponse), nil
	}
	return nil, &settledUsage
}

func preConsumeUsage(usage *dto.RealtimeUsage, totalUsage *dto.RealtimeUsage) (int, error) {
	if usage == nil || totalUsage == nil {
		return 0, fmt.Errorf("invalid usage pointer")
	}

	totalUsage.TotalTokens += usage.TotalTokens
	totalUsage.InputTokens += usage.InputTokens
	totalUsage.OutputTokens += usage.OutputTokens
	totalUsage.InputTokenDetails.CachedTokens += usage.InputTokenDetails.CachedTokens
	totalUsage.InputTokenDetails.CachedCreationTokens += usage.InputTokenDetails.CachedCreationTokens
	totalUsage.InputTokenDetails.CacheWriteTokens += usage.InputTokenDetails.CacheWriteTokens
	totalUsage.InputTokenDetails.CacheCreationInputTokens += usage.InputTokenDetails.CacheCreationInputTokens
	totalUsage.InputTokenDetails.TextTokens += usage.InputTokenDetails.TextTokens
	totalUsage.InputTokenDetails.AudioTokens += usage.InputTokenDetails.AudioTokens
	totalUsage.InputTokenDetails.ImageTokens += usage.InputTokenDetails.ImageTokens
	if usage.InputTokenDetails.CachedTokensDetails != nil {
		var merged dto.CachedTokenDetails
		if existing := totalUsage.InputTokenDetails.Clone().CachedTokensDetails; existing != nil {
			merged = *existing
		}
		addOptionalInt := func(dst **int, src *int) {
			if src == nil {
				return
			}
			v := *src
			if *dst != nil {
				v += **dst
			}
			*dst = &v
		}
		addOptionalInt(&merged.TextTokens, usage.InputTokenDetails.CachedTokensDetails.TextTokens)
		addOptionalInt(&merged.ImageTokens, usage.InputTokenDetails.CachedTokensDetails.ImageTokens)
		addOptionalInt(&merged.AudioTokens, usage.InputTokenDetails.CachedTokensDetails.AudioTokens)
		totalUsage.InputTokenDetails.CachedTokensDetails = &merged
	}
	if usage.InputTokenDetails.CacheWriteTokensDetails != nil {
		var merged dto.CacheWriteTokenDetails
		if totalUsage.InputTokenDetails.CacheWriteTokensDetails != nil {
			merged = *totalUsage.InputTokenDetails.CacheWriteTokensDetails
		}
		merged.TTL30mTokens += usage.InputTokenDetails.CacheWriteTokensDetails.TTL30mTokens
		merged.TTL12hTokens += usage.InputTokenDetails.CacheWriteTokensDetails.TTL12hTokens
		totalUsage.InputTokenDetails.CacheWriteTokensDetails = &merged
	}
	totalUsage.OutputTokenDetails.TextTokens += usage.OutputTokenDetails.TextTokens
	totalUsage.OutputTokenDetails.AudioTokens += usage.OutputTokenDetails.AudioTokens
	totalUsage.OutputTokenDetails.ImageTokens += usage.OutputTokenDetails.ImageTokens
	totalUsage.OutputTokenDetails.ReasoningTokens += usage.OutputTokenDetails.ReasoningTokens
	// Usage is accumulated for the single settlement at session end.
	return 0, nil
}
