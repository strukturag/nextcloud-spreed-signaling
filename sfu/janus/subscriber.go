/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2017 struktur AG
 *
 * @author Joachim Bauch <bauch@struktur.de>
 *
 * @license GNU AGPL version 3 or any later version
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */
package janus

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu"
	sfuinternal "github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus/janus"
)

type janusSubscriber struct {
	janusClient

	publisher api.PublicSessionId

	// attachHandle, when non-nil, replaces the default local-publisher lookup
	// (getOrCreateSubscriberHandle) when a fresh subscriber handle has to be
	// attached during a re-join (JANUS_VIDEOROOM_ERROR_ALREADY_JOINED).
	// Remote subscribers set it: their publisher exists only in
	// janusSFU.remotePublishers, never in janusSFU.publishers, so getPublisher
	// would block until the context deadline and tear down the call.
	// Returns the new handle and the room id to (re-)join.
	attachHandle func(ctx context.Context) (*janus.Handle, uint64, error)

	// self, when non-nil, is the subscriber that was returned to the listener
	// and must be passed to its callbacks. Remote subscribers set it, as they
	// embed this object and would not be recognized by the listener otherwise.
	self sfu.Subscriber

	// releaseRemote, when non-nil, releases the remote publisher used by this
	// subscriber. Set by remote subscribers.
	releaseRemote func(ctx context.Context)

	// The following fields are only accessed from the run loop.
	requestedSubstream int
	currentSubstream   int
	heldSubstream      int
	holdGeneration     uint64
}

func (p *janusSubscriber) listenerSubscriber() sfu.Subscriber {
	if p.self != nil {
		return p.self
	}

	return p
}

func (p *janusSubscriber) Publisher() api.PublicSessionId {
	return p.publisher
}

func (p *janusSubscriber) handleEvent(event *janus.EventMsg) {
	if videoroom := getPluginStringValue(event.Plugindata, pluginVideoRoom, "videoroom"); videoroom != "" {
		ctx := context.TODO()
		switch videoroom {
		case "destroyed":
			p.logger.Printf("Subscriber %d: associated room has been destroyed, closing", p.handleId.Load())
			go p.Close(ctx)
		case "updated":
			streams, ok := getPluginValue(event.Plugindata, pluginVideoRoom, "streams").([]any)
			if !ok || len(streams) == 0 {
				// The streams list will be empty if no stream was changed.
				return
			}

			for _, stream := range streams {
				if stream, ok := api.ConvertStringMap(stream); ok {
					if (stream["type"] == "audio" || stream["type"] == "video") && stream["active"] != false {
						return
					}
				}
			}

			p.logger.Printf("Subscriber %d: received updated event with no active media streams, closing", p.handleId.Load())
			go p.Close(ctx)
		case "event":
			// Handle renegotiations and substream changes, but ignore other
			// events like selected temporal layer.
			if getPluginStringValue(event.Plugindata, pluginVideoRoom, "configured") == "ok" &&
				event.Jsep != nil && event.Jsep["type"] == "offer" && event.Jsep["sdp"] != nil {
				p.logger.Printf("Subscriber %d: received updated offer", p.handleId.Load())
				p.listener.OnUpdateOffer(p, event.Jsep)
			} else if !p.handleSubstreamEvent(event) {
				p.logger.Printf("Subscriber %d: received unsupported event %+v", p.handleId.Load(), event)
			}
		case "slow_link":
			// Ignore, processed through "handleSlowLink" in the general events.
		default:
			p.logger.Printf("Unsupported videoroom event %s for subscriber %d: %+v", videoroom, p.handleId.Load(), event)
		}
	} else {
		p.logger.Printf("Unsupported event for subscriber %d: %+v", p.handleId.Load(), event)
	}
}

func (p *janusSubscriber) handleHangup(event *janus.HangupMsg) {
	p.logger.Printf("Subscriber %d received hangup (%s), closing", p.handleId.Load(), event.Reason)
	go p.Close(context.Background())
}

func (p *janusSubscriber) handleDetached(event *janus.DetachedMsg) {
	p.logger.Printf("Subscriber %d received detached, closing", p.handleId.Load())
	go p.Close(context.Background())
}

func (p *janusSubscriber) handleConnected(event *janus.WebRTCUpMsg) {
	p.logger.Printf("Subscriber %d received connected", p.handleId.Load())
	p.mcu.SubscriberConnected(p.Id(), p.publisher, p.streamType)
}

func (p *janusSubscriber) handleSlowLink(event *janus.SlowLinkMsg) {
	if event.Uplink {
		p.logger.Printf("Subscriber %s (%d) is reporting %d lost packets on the uplink (Janus -> client)", p.listener.PublicId(), p.handleId.Load(), event.Lost)
	} else {
		p.logger.Printf("Subscriber %s (%d) is reporting %d lost packets on the downlink (client -> Janus)", p.listener.PublicId(), p.handleId.Load(), event.Lost)
	}
}

func (p *janusSubscriber) handleMedia(event *janus.MediaMsg) {
	// Only triggered for publishers
}

func (p *janusSubscriber) resetSubstreamHold() {
	p.requestedSubstream = noSubstream
	p.currentSubstream = noSubstream
	p.heldSubstream = noSubstream
	p.holdGeneration++
}

func (p *janusSubscriber) updateRequestedSubstream(stream *streamSelection) {
	if stream == nil || stream.substream == nil || *stream.substream == p.requestedSubstream {
		return
	}

	p.requestedSubstream = *stream.substream
	p.heldSubstream = noSubstream
	p.holdGeneration++
}

func (p *janusSubscriber) targetSubstream() int {
	if p.requestedSubstream == noSubstream {
		return defaultSubstreamTarget
	}

	return p.requestedSubstream
}

func (p *janusSubscriber) handleSubstreamEvent(event *janus.EventMsg) bool {
	value := getPluginValue(event.Plugindata, pluginVideoRoom, "substream")
	if value == nil {
		return false
	}

	substream, err := convertIntValue(value)
	if err != nil {
		p.logger.Printf("Subscriber %d: invalid substream %+v: %s", p.handleId.Load(), value, err)
		return true
	}

	p.handleSubstreamChanged(int(substream))
	return true
}

func (p *janusSubscriber) handleSubstreamChanged(substream int) {
	previous := p.currentSubstream
	p.currentSubstream = substream

	hold := p.mcu.settings.SimulcastHold()
	if hold <= 0 || previous == noSubstream || substream >= previous {
		return
	}

	if substream >= p.targetSubstream() {
		return
	}
	if p.heldSubstream != noSubstream && substream >= p.heldSubstream {
		return
	}

	p.logger.Printf("Subscriber %d: fell back to substream %d (requested %d), keeping it for %s", p.handleId.Load(), substream, p.targetSubstream(), hold)
	p.heldSubstream = substream
	p.holdGeneration++
	generation := p.holdGeneration
	p.configureSubstream(substream)

	closeChan := p.closeChan
	time.AfterFunc(hold, func() {
		select {
		case p.deferred <- func() {
			p.releaseSubstreamHold(generation)
		}:
		case <-closeChan:
		}
	})
}

func (p *janusSubscriber) releaseSubstreamHold(generation uint64) {
	if p.heldSubstream == noSubstream || p.holdGeneration != generation {
		return
	}

	p.logger.Printf("Subscriber %d: switching back to requested substream %d", p.handleId.Load(), p.targetSubstream())
	p.heldSubstream = noSubstream
	p.configureSubstream(p.targetSubstream())
}

func (p *janusSubscriber) configureSubstream(substream int) {
	handle := p.handle.Load()
	if handle == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), p.mcu.settings.Timeout())
	defer cancel()

	configure_msg := api.StringMap{
		"request":   "configure",
		"substream": substream,
	}
	if _, err := handle.Message(ctx, configure_msg, nil); err != nil {
		p.logger.Printf("Subscriber %d: could not configure substream %d: %s", p.handleId.Load(), substream, err)
	}
}

// markReconnecting discards events until a new handle has been stored. The lock
// makes sure this doesn't interfere with a handle being replaced concurrently.
func (p *janusSubscriber) markReconnecting() {
	p.mcu.mu.Lock()
	defer p.mcu.mu.Unlock()

	p.reconnecting.Store(true)
}

// reattach replaces the handle after a reconnect with one created by the given
// function. Returns "false" without an error if the subscriber was closed or
// got another handle in the meantime.
func (p *janusSubscriber) reattach(attach func(ctx context.Context) (*janus.Handle, uint64, error)) (bool, error) {
	previous, generation := p.reconnectState()
	if previous == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), p.mcu.settings.Timeout())
	defer cancel()
	handle, roomId, err := attach(ctx)
	// A lookup may have waited for the publisher across a close or another reconnect.
	p.mu.Lock()
	p.mcu.mu.Lock()
	if p.handle.Load() != previous || generation != p.mcu.reconnectSession {
		p.mcu.mu.Unlock()
		p.mu.Unlock()
		if handle != nil {
			_, _ = handle.Detach(ctx)
		}
		return false, nil
	}
	if err != nil {
		p.mcu.mu.Unlock()
		p.mu.Unlock()
		return false, err
	}

	p.handle.Store(handle)
	p.handleId.Store(handle.Id)
	p.roomId = roomId
	p.sid = strconv.FormatUint(handle.Id, 10)
	p.reconnecting.Store(false)
	p.mcu.mu.Unlock()
	p.mu.Unlock()
	p.notifyHandleChanged()
	if _, err := previous.Detach(ctx); err != nil {
		p.logger.Printf("Error detaching old subscriber handle %d: %s", previous.Id, err)
	}
	return true, nil
}

func (p *janusSubscriber) NotifyReconnected() {
	reattached, err := p.reattach(func(ctx context.Context) (*janus.Handle, uint64, error) {
		handle, pub, err := p.mcu.getOrCreateSubscriberHandle(ctx, p.publisher, p.streamType)
		if err != nil {
			return nil, 0, err
		}

		return handle, pub.roomId, nil
	})
	if err != nil {
		// TODO(jojo): Retry?
		p.logger.Printf("Could not reconnect subscriber for publisher %s: %s", p.publisher, err)
		p.Close(context.Background())
		return
	} else if !reattached {
		return
	}

	p.listener.SubscriberSidUpdated(p)
	p.logger.Printf("Subscriber %d for publisher %s reconnected on handle %d", p.id, p.publisher, p.handleId.Load())
}

func (p *janusSubscriber) closeClient(ctx context.Context) bool {
	if !p.janusClient.closeClient(ctx) {
		return false
	}

	p.mcu.stats.DecSubscriber(p.streamType)
	return true
}

func (p *janusSubscriber) Close(ctx context.Context) {
	p.mu.Lock()
	closed := p.closeClient(ctx)
	p.mu.Unlock()

	if closed {
		p.mcu.SubscriberDisconnected(p.Id(), p.publisher, p.streamType)
	}
	p.mcu.unregisterClient(p)
	p.listener.SubscriberClosed(p.listenerSubscriber())
	p.janusClient.Close(ctx)
}

// closeFailed closes the subscriber after joining the room has failed. The
// remote publisher (if any) is released asynchronously, as this could involve
// requests to another proxy which must not delay notifying about the error.
func (p *janusSubscriber) closeFailed() {
	p.Close(context.Background())

	if p.releaseRemote != nil {
		p.mcu.pendingCloses.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), p.mcu.settings.Timeout())
			defer cancel()

			p.releaseRemote(ctx)
		})
	}
}

func (p *janusSubscriber) joinRoom(ctx context.Context, stream *streamSelection, callback func(error, api.StringMap)) {
	handle := p.handle.Load()
	if handle == nil {
		callback(sfu.ErrNotConnected, nil)
		return
	}

	waiter, stop := p.mcu.newPublisherConnectedWaiter(p.publisher, p.streamType)
	defer func() {
		stop()
	}()

	loggedNotPublishingYet := false

	// When re-joining on a new handle, the event loop for that handle is only
	// started once joinRoom has returned, i.e. after the callback has sent the
	// new offer. Janus in full-trickle mode often emits its local candidate
	// before the offer. An event loop that is already running would forward
	// that candidate to the client first, and clients that create the receiving
	// connection from the offer then lose it.
	var rejoinHandle *janus.Handle
	var rejoinCloseChan chan struct{}
	defer func() {
		if rejoinHandle != nil {
			go p.run(rejoinHandle, rejoinCloseChan)
		}
	}()
retry:
	join_msg := api.StringMap{
		"request": "join",
		"ptype":   "subscriber",
		"room":    p.roomId,
	}
	if p.mcu.isMultistream() {
		join_msg["streams"] = []api.StringMap{
			{
				"feed": streamTypeUserIds[p.streamType],
			},
		}
	} else {
		join_msg["feed"] = streamTypeUserIds[p.streamType]
	}
	if stream != nil {
		stream.AddToMessage(join_msg)
	}
	join_response, err := handle.Message(ctx, join_msg, nil)
	if err != nil {
		callback(err, nil)
		return
	}

	if error_code := getPluginIntValue(p.logger, join_response.Plugindata, pluginVideoRoom, "error_code"); error_code > 0 {
		switch error_code {
		case janus.JANUS_VIDEOROOM_ERROR_ALREADY_JOINED:
			// The subscriber is already connected to the room. This can happen
			// if a client leaves a call but keeps the subscriber objects active.
			// On joining the call again, the subscriber tries to join on the
			// MCU which will fail because he is still connected.
			// To get a new Offer SDP, we have to tear down the session on the
			// MCU and join again.
			p.mu.Lock()
			p.closeClient(ctx)
			p.mu.Unlock()

			var roomId uint64
			if p.attachHandle != nil {
				// Remote subscriber: attach a fresh handle directly, the
				// publisher will never appear in m.publishers.
				handle, roomId, err = p.attachHandle(ctx)
			} else {
				var pub *janusPublisher
				handle, pub, err = p.mcu.getOrCreateSubscriberHandle(ctx, p.publisher, p.streamType)
				if err == nil {
					roomId = pub.roomId
				}
			}
			if err != nil {
				// Reconnection didn't work, need to unregister/remove subscriber
				// so a new object will be created if the request is retried.
				p.closeFailed()
				callback(fmt.Errorf("already connected as subscriber for %s, error during re-joining: %s", p.streamType, err), nil)
				return
			}

			// The new handle replaces the one of a reconnect that might have
			// been started in the meantime, so its events must be processed.
			p.mcu.mu.Lock()
			prev := p.handle.Swap(handle)
			p.reconnecting.Store(false)
			p.mcu.mu.Unlock()
			if prev != nil {
				if _, err := prev.Detach(context.Background()); err != nil {
					p.logger.Printf("Error detaching old subscriber handle %d: %s", prev.Id, err)
				}
			}
			p.handleId.Store(handle.Id)
			p.roomId = roomId
			p.sid = strconv.FormatUint(handle.Id, 10)
			p.listener.SubscriberSidUpdated(p.listenerSubscriber())
			p.closeChan = make(chan struct{}, 1)
			p.mcu.stats.IncSubscriber(p.streamType)
			// The event loop is started when joinRoom returns, see above.
			rejoinHandle, rejoinCloseChan = handle, p.closeChan
			p.logger.Printf("Already connected subscriber %d for %s, leaving and re-joining on handle %d", p.id, p.streamType, p.handleId.Load())
			goto retry
		case janus.JANUS_VIDEOROOM_ERROR_NO_SUCH_ROOM:
			fallthrough
		case janus.JANUS_VIDEOROOM_ERROR_NO_SUCH_FEED:
			switch error_code {
			case janus.JANUS_VIDEOROOM_ERROR_NO_SUCH_ROOM:
				p.logger.Printf("Publisher %s not created yet for %s, not joining room %d as subscriber", p.publisher, p.streamType, p.roomId)
				p.closeFailed()
				callback(fmt.Errorf("Publisher %s not created yet for %s", p.publisher, p.streamType), nil)
				return
			case janus.JANUS_VIDEOROOM_ERROR_NO_SUCH_FEED:
				p.logger.Printf("Publisher %s not sending yet for %s, wait and retry to join room %d as subscriber", p.publisher, p.streamType, p.roomId)
			}

			if !loggedNotPublishingYet {
				loggedNotPublishingYet = true
				sfuinternal.StatsWaitingForPublisherTotal.WithLabelValues(string(p.streamType)).Inc()
			}

			if err := waiter.Wait(ctx); err != nil {
				p.closeFailed()
				callback(err, nil)
				return
			}
			// A notified waiter never blocks again, so a new one is required in
			// case the publisher is still not sending. It must be created before
			// joining again to not miss a publisher connecting in the meantime.
			stop()
			waiter, stop = p.mcu.newPublisherConnectedWaiter(p.publisher, p.streamType)
			p.logger.Printf("Retry subscribing %s from %s", p.streamType, p.publisher)
			goto retry
		default:
			// TODO(jojo): Should we handle other errors, too?
			callback(fmt.Errorf("error joining room as subscriber: %+v", join_response), nil)
			return
		}
	}
	// p.logger.Println("Joined as listener", join_response)

	p.session = join_response.Session
	callback(nil, join_response.Jsep)
}

func (p *janusSubscriber) update(ctx context.Context, stream *streamSelection, callback func(error, api.StringMap)) {
	handle := p.handle.Load()
	if handle == nil {
		callback(sfu.ErrNotConnected, nil)
		return
	}

	configure_msg := api.StringMap{
		"request": "configure",
		"update":  true,
	}
	if stream != nil {
		stream.AddToMessage(configure_msg)
	}
	configure_response, err := handle.Message(ctx, configure_msg, nil)
	if err != nil {
		callback(err, nil)
		return
	}

	callback(nil, configure_response.Jsep)
}

func (p *janusSubscriber) SendMessage(ctx context.Context, message *api.MessageClientMessage, data *api.MessageClientMessageData, callback func(error, api.StringMap)) {
	sfuinternal.StatsMcuMessagesTotal.WithLabelValues(data.Type).Inc()
	jsep_msg := data.Payload
	switch data.Type {
	case "requestoffer":
		fallthrough
	case "sendoffer":
		p.queueDeferred(func() {
			msgctx, cancel := context.WithTimeout(context.Background(), p.mcu.settings.Timeout())
			defer cancel()

			stream, err := parseStreamSelection(jsep_msg)
			if err != nil {
				go callback(err, nil)
				return
			}

			if data.Sid == "" || data.Sid != p.Sid() {
				p.resetSubstreamHold()
				p.joinRoom(msgctx, stream, callback)
			} else {
				p.updateRequestedSubstream(stream)
				p.update(msgctx, stream, callback)
			}
		}, callback)
	case "answer":
		p.queueDeferred(func() {
			if api.FilterSDPCandidates(data.AnswerSdp, p.mcu.settings.allowedCandidates.Load(), p.mcu.settings.blockedCandidates.Load()) {
				// Update request with filtered SDP.
				marshalled, err := data.AnswerSdp.Marshal()
				if err != nil {
					go callback(fmt.Errorf("could not marshal filtered answer: %w", err), nil)
					return
				}

				jsep_msg["sdp"] = string(marshalled)
			}

			msgctx, cancel := context.WithTimeout(context.Background(), p.mcu.settings.Timeout())
			defer cancel()

			if data.Sid == "" || data.Sid == p.Sid() {
				p.sendAnswer(msgctx, jsep_msg, callback)
			} else {
				go callback(fmt.Errorf("answer message sid (%s) does not match subscriber sid (%s)", data.Sid, p.Sid()), nil)
			}
		}, callback)
	case "candidate":
		if api.FilterCandidate(data.Candidate, p.mcu.settings.allowedCandidates.Load(), p.mcu.settings.blockedCandidates.Load()) {
			go callback(api.ErrCandidateFiltered, nil)
			return
		}

		p.queueDeferred(func() {
			msgctx, cancel := context.WithTimeout(context.Background(), p.mcu.settings.Timeout())
			defer cancel()

			if data.Sid == "" || data.Sid == p.Sid() {
				p.sendCandidate(msgctx, jsep_msg["candidate"], callback)
			} else {
				go callback(fmt.Errorf("candidate message sid (%s) does not match subscriber sid (%s)", data.Sid, p.Sid()), nil)
			}
		}, callback)
	case "endOfCandidates":
		// Ignore
	case "selectStream":
		stream, err := parseStreamSelection(jsep_msg)
		if err != nil {
			go callback(err, nil)
			return
		}

		if stream == nil || !stream.HasValues() {
			// Nothing to do
			go callback(nil, nil)
			return
		}

		p.queueDeferred(func() {
			msgctx, cancel := context.WithTimeout(context.Background(), p.mcu.settings.Timeout())
			defer cancel()

			p.updateRequestedSubstream(stream)
			p.selectStream(msgctx, stream, callback)
		}, callback)
	default:
		// Return error asynchronously
		go callback(fmt.Errorf("unsupported message type: %s", data.Type), nil)
	}
}
