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
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pion/sdp/v3"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/async"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu"
	sfuinternal "github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/internal"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/janus/janus"
)

const (
	ExtensionUrlPlayoutDelay     = "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay"
	ExtensionUrlVideoOrientation = "urn:3gpp:video-orientation"
)

const (
	// Intervals between attempts to attach a publisher again after a reconnect.
	initialReattachInterval = 100 * time.Millisecond
	maxReattachInterval     = time.Second
)

const (
	sdpHasOffer  = 1
	sdpHasAnswer = 2
)

type janusPublisher struct {
	janusClient

	id        api.PublicSessionId
	settings  sfu.NewPublisherSettings
	stats     publisherStatsCounter
	sdpFlags  internal.Flags
	sdpReady  *internal.Closer
	offerSdp  atomic.Pointer[sdp.SessionDescription]
	answerSdp atomic.Pointer[sdp.SessionDescription]

	signaler        *async.Signaler
	releaseSignaler async.ReleaseFunc
}

func (p *janusPublisher) PublisherId() api.PublicSessionId {
	return p.id
}

func (p *janusPublisher) handleEvent(event *janus.EventMsg) {
	if videoroom := getPluginStringValue(event.Plugindata, pluginVideoRoom, "videoroom"); videoroom != "" {
		ctx := context.TODO()
		switch videoroom {
		case "destroyed":
			p.logger.Printf("Publisher %d: associated room has been destroyed, closing", p.handleId.Load())
			go p.Close(ctx)
		case "slow_link":
			// Ignore, processed through "handleSlowLink" in the general events.
		default:
			p.logger.Printf("Unsupported videoroom publisher event in %d: %+v", p.handleId.Load(), event)
		}
	} else {
		p.logger.Printf("Unsupported publisher event in %d: %+v", p.handleId.Load(), event)
	}
}

func (p *janusPublisher) handleHangup(event *janus.HangupMsg) {
	p.logger.Printf("Publisher %d received hangup (%s), closing", p.handleId.Load(), event.Reason)
	go p.Close(context.Background())
}

func (p *janusPublisher) handleDetached(event *janus.DetachedMsg) {
	p.logger.Printf("Publisher %d received detached, closing", p.handleId.Load())
	go p.Close(context.Background())
}

func (p *janusPublisher) handleConnected(event *janus.WebRTCUpMsg) {
	p.logger.Printf("Publisher %d received connected", p.handleId.Load())
	p.signaler.Signal()
}

func (p *janusPublisher) handleSlowLink(event *janus.SlowLinkMsg) {
	if event.Uplink {
		p.logger.Printf("Publisher %s (%d) is reporting %d lost packets on the uplink (Janus -> client)", p.listener.PublicId(), p.handleId.Load(), event.Lost)
	} else {
		p.logger.Printf("Publisher %s (%d) is reporting %d lost packets on the downlink (client -> Janus)", p.listener.PublicId(), p.handleId.Load(), event.Lost)
	}
}

func (p *janusPublisher) handleMedia(event *janus.MediaMsg) {
	mediaType := sfu.StreamType(event.Type)
	if mediaType == sfu.StreamTypeVideo && p.streamType == sfu.StreamTypeScreen {
		// We want to differentiate between audio, video and screensharing
		mediaType = p.streamType
	}

	p.stats.EnableStream(mediaType, event.Receiving)
}

func (p *janusPublisher) HasMedia(mt sfu.MediaType) bool {
	return (p.settings.MediaTypes & mt) == mt
}

func (p *janusPublisher) SetMedia(mt sfu.MediaType) {
	p.settings.MediaTypes = mt
}

func (p *janusPublisher) NotifyReconnected() {
	m := p.mcu
	previous, generation := p.reconnectState()
	if previous == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.settings.Timeout())
	defer cancel()
	backoff, err := async.NewExponentialBackoff(initialReattachInterval, maxReattachInterval)
	if err != nil {
		p.logger.Printf("Could not create exponential backoff: %s", err)
		return
	}

	handle, session, roomId, _, err := m.getOrCreatePublisherHandle(ctx, p.id, p.streamType, p.settings)
	for err != nil {
		p.logger.Printf("Could not reconnect publisher %s: %s", p.id, err)
		backoff.Wait(ctx)
		if current, currentGeneration := p.reconnectState(); current != previous || currentGeneration != generation {
			// Closed in the meantime or processed by another reconnect.
			return
		}
		if ctx.Err() != nil {
			// Close so the session no longer uses the publisher with the old handle
			// and a new one can be created.
			p.logger.Printf("Publisher %s could not be reconnected, closing", p.id)
			p.Close(context.Background())
			return
		}

		handle, session, roomId, _, err = m.getOrCreatePublisherHandle(ctx, p.id, p.streamType, p.settings)
	}

	// Do not publish a handle from an obsolete session or revive a closed client.
	p.mu.Lock()
	m.mu.Lock()
	key := sfu.GetStreamId(p.id, p.streamType)
	if p.handle.Load() != previous || generation != m.reconnectSession ||
		(generation != nil && (m.reattaching[key] != p || generation.Id != session)) {
		m.mu.Unlock()
		p.mu.Unlock()
		_, _ = handle.Request(ctx, api.StringMap{"request": "destroy", "room": roomId})
		_, _ = handle.Detach(ctx)
		return
	}
	p.handle.Store(handle)
	p.handleId.Store(handle.Id)
	p.session = session
	p.roomId = roomId
	p.reconnecting.Store(false)
	if m.reattaching[key] == p {
		m.registerPublisherLocked(key, p)
	}
	m.mu.Unlock()
	p.mu.Unlock()
	p.notifyHandleChanged()
	if _, err := previous.Detach(ctx); err != nil {
		p.logger.Printf("Error detaching old publisher handle %d: %s", previous.Id, err)
	}
	p.logger.Printf("Publisher %s reconnected on handle %d", p.id, p.handleId.Load())
}

func (p *janusPublisher) Close(ctx context.Context) {
	notify := false
	p.mu.Lock()
	if handle := p.handle.Load(); handle != nil && p.roomId != 0 {
		destroy_msg := api.StringMap{
			"request": "destroy",
			"room":    p.roomId,
		}
		if _, err := handle.Request(ctx, destroy_msg); err != nil {
			p.logger.Printf("Error destroying room %d: %s", p.roomId, err)
		} else {
			p.logger.Printf("Room %d destroyed", p.roomId)
		}
		p.mcu.mu.Lock()
		key := sfu.GetStreamId(p.id, p.streamType)
		if p.mcu.reattaching[key] == p {
			delete(p.mcu.reattaching, key)
		}
		if p.mcu.publishers[key] == p {
			delete(p.mcu.publishers, key)
		}
		p.mcu.mu.Unlock()
		p.roomId = 0
		notify = true
	}
	p.closeClient(ctx)
	p.mu.Unlock()

	p.releaseSignaler()
	p.stats.Reset()

	if notify {
		sfuinternal.StatsPublishersCurrent.WithLabelValues(string(p.streamType)).Dec()
		p.mcu.unregisterClient(p)
		p.listener.PublisherClosed(p)
	}
	p.janusClient.Close(ctx)
}

func (p *janusPublisher) SendMessage(ctx context.Context, message *api.MessageClientMessage, data *api.MessageClientMessageData, callback func(error, api.StringMap)) {
	sfuinternal.StatsMcuMessagesTotal.WithLabelValues(data.Type).Inc()
	jsep_msg := data.Payload
	switch data.Type {
	case "offer":
		p.queueDeferred(func() {
			if data.OfferSdp == nil {
				// Should have been checked before.
				go callback(errors.New("no sdp found in offer"), nil)
				return
			}

			if api.FilterSDPCandidates(data.OfferSdp, p.mcu.settings.allowedCandidates.Load(), p.mcu.settings.blockedCandidates.Load()) {
				// Update request with filtered SDP.
				marshalled, err := data.OfferSdp.Marshal()
				if err != nil {
					go callback(fmt.Errorf("could not marshal filtered offer: %w", err), nil)
					return
				}

				jsep_msg["sdp"] = string(marshalled)
			}

			p.offerSdp.Store(data.OfferSdp)
			p.sdpFlags.Add(sdpHasOffer)
			if p.sdpFlags.Get() == sdpHasAnswer|sdpHasOffer {
				p.sdpReady.Close()
			}

			// TODO Tear down previous publisher and get a new one if sid does
			// not match?
			msgctx, cancel := context.WithTimeout(context.Background(), p.mcu.settings.Timeout())
			defer cancel()

			p.sendOffer(msgctx, jsep_msg, func(err error, jsep api.StringMap) {
				if err != nil {
					callback(err, jsep)
					return
				}

				sdpString, found := api.GetStringMapEntry[string](jsep, "sdp")
				if !found {
					p.logger.Printf("No/invalid sdp found in answer %+v", jsep)
				} else if answerSdp, err := api.ParseSDP(sdpString); err != nil {
					p.logger.Printf("Error parsing answer sdp %+v: %s", sdpString, err)
					p.answerSdp.Store(nil)
					p.sdpFlags.Remove(sdpHasAnswer)
				} else {
					// Note: we don't need to filter the SDP received from Janus.
					p.answerSdp.Store(answerSdp)
					p.sdpFlags.Add(sdpHasAnswer)
					if p.sdpFlags.Get() == sdpHasAnswer|sdpHasOffer {
						p.sdpReady.Close()
					}
				}

				callback(nil, jsep)
			})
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
				go callback(fmt.Errorf("candidate message sid (%s) does not match publisher sid (%s)", data.Sid, p.Sid()), nil)
			}
		}, callback)
	case "endOfCandidates":
		// Ignore
	default:
		go callback(fmt.Errorf("unsupported message type: %s", data.Type), nil)
	}
}

func getFmtpValue(fmtp string, key string) (string, bool) {
	for part := range internal.SplitEntries(fmtp, ";") {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}

		if strings.EqualFold(strings.TrimSpace(kv[0]), key) {
			return strings.TrimSpace(kv[1]), true
		}

	}
	return "", false
}

func (p *janusPublisher) GetStreams(ctx context.Context) ([]sfu.PublisherStream, error) {
	offerSdp := p.offerSdp.Load()
	answerSdp := p.answerSdp.Load()
	if offerSdp == nil || answerSdp == nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.sdpReady.C:
			offerSdp = p.offerSdp.Load()
			answerSdp = p.answerSdp.Load()
			if offerSdp == nil || answerSdp == nil {
				// Only can happen on invalid SDPs.
				return nil, errors.New("no offer and/or answer processed yet")
			}
		}
	}

	var streams []sfu.PublisherStream
	for idx, m := range answerSdp.MediaDescriptions {
		mid, found := m.Attribute(sdp.AttrKeyMID)
		if !found {
			continue
		}

		s := sfu.PublisherStream{
			Mid:    mid,
			Mindex: idx,
			Type:   m.MediaName.Media,
		}

		if len(m.MediaName.Formats) == 0 {
			continue
		}

		if strings.EqualFold(s.Type, "application") && strings.EqualFold(m.MediaName.Formats[0], "webrtc-datachannel") {
			s.Type = "data"
			streams = append(streams, s)
			continue
		}

		pt, err := strconv.ParseInt(m.MediaName.Formats[0], 10, 8)
		if err != nil {
			continue
		}

		answerCodec, err := answerSdp.GetCodecForPayloadType(uint8(pt))
		if err != nil {
			continue
		}

		switch {
		case strings.EqualFold(s.Type, "audio"):
			s.Codec = answerCodec.Name
			if value, found := getFmtpValue(answerCodec.Fmtp, "useinbandfec"); found && value == "1" {
				s.Fec = true
			}
			if value, found := getFmtpValue(answerCodec.Fmtp, "usedtx"); found && value == "1" {
				s.Dtx = true
			}
			if value, found := getFmtpValue(answerCodec.Fmtp, "stereo"); found && value == "1" {
				s.Stereo = true
			}
		case strings.EqualFold(s.Type, "video"):
			s.Codec = answerCodec.Name
			// TODO: Determine if SVC is used.
			s.Svc = false

			if strings.EqualFold(answerCodec.Name, "vp9") {
				// Parse VP9 profile from "profile-id=XXX"
				// Exampe: "a=fmtp:98 profile-id=0"
				if profile, found := getFmtpValue(answerCodec.Fmtp, "profile-id"); found {
					s.ProfileVP9 = profile
				}
			} else if strings.EqualFold(answerCodec.Name, "h264") {
				// Parse H.264 profile from "profile-level-id=XXX"
				// Example: "a=fmtp:104 level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=42001f"
				if profile, found := getFmtpValue(answerCodec.Fmtp, "profile-level-id"); found {
					s.ProfileH264 = profile
				}
			}

			var extmap sdp.ExtMap
			for _, a := range m.Attributes {
				switch a.Key {
				case sdp.AttrKeyExtMap:
					if err := extmap.Unmarshal(extmap.Name() + ":" + a.Value); err != nil {
						p.logger.Printf("Error parsing extmap %s: %s", a.Value, err)
						continue
					}

					switch extmap.URI.String() {
					case ExtensionUrlPlayoutDelay:
						s.ExtIdPlayoutDelay = extmap.Value
					case ExtensionUrlVideoOrientation:
						s.ExtIdVideoOrientation = extmap.Value
					}
				case "simulcast":
					s.Simulcast = true
				case sdp.AttrKeySSRCGroup:
					if strings.HasPrefix(a.Value, "SIM ") {
						s.Simulcast = true
					}
				}
			}

			for _, a := range offerSdp.MediaDescriptions[idx].Attributes {
				switch a.Key {
				case "simulcast":
					s.Simulcast = true
				case sdp.AttrKeySSRCGroup:
					if strings.HasPrefix(a.Value, "SIM ") {
						s.Simulcast = true
					}
				}
			}

		case strings.EqualFold(s.Type, "data"):
			// Already handled above.
		default:
			p.logger.Printf("Skip type %s", s.Type)
			continue
		}

		streams = append(streams, s)
	}

	return streams, nil
}

func getPublisherRemoteId(id api.PublicSessionId, remoteId api.PublicSessionId, hostname string, port int, rtcpPort int) string {
	return fmt.Sprintf("%s-%s@%s:%d:%d", id, remoteId, hostname, port, rtcpPort)
}

func (p *janusPublisher) PublishRemote(ctx context.Context, remoteId api.PublicSessionId, hostname string, port int, rtcpPort int) error {
	handle := p.handle.Load()
	if handle == nil {
		return sfu.ErrNotConnected
	}

	msg := api.StringMap{
		"request":      "publish_remotely",
		"room":         p.roomId,
		"publisher_id": streamTypeUserIds[p.streamType],
		"remote_id":    getPublisherRemoteId(p.id, remoteId, hostname, port, rtcpPort),
		"host":         hostname,
		"port":         port,
		"rtcp_port":    rtcpPort,
	}
	response, err := handle.Request(ctx, msg)
	if err != nil {
		return err
	}

	errorMessage := getPluginStringValue(response.PluginData, pluginVideoRoom, "error")
	errorCode := getPluginIntValue(p.logger, response.PluginData, pluginVideoRoom, "error_code")
	if errorMessage != "" || errorCode != 0 {
		if errorCode == 0 {
			errorCode = 500
		}
		if errorMessage == "" {
			errorMessage = "unknown error"
		}

		return &janus.ErrorMsg{
			Err: janus.ErrorData{
				Code:   int(errorCode),
				Reason: errorMessage,
			},
		}
	}

	p.logger.Printf("Publishing %s to %s (port=%d, rtcpPort=%d) for %s", p.id, hostname, port, rtcpPort, remoteId)
	return nil
}

func (p *janusPublisher) UnpublishRemote(ctx context.Context, remoteId api.PublicSessionId, hostname string, port int, rtcpPort int) error {
	handle := p.handle.Load()
	if handle == nil {
		return sfu.ErrNotConnected
	}

	msg := api.StringMap{
		"request":      "unpublish_remotely",
		"room":         p.roomId,
		"publisher_id": streamTypeUserIds[p.streamType],
		"remote_id":    getPublisherRemoteId(p.id, remoteId, hostname, port, rtcpPort),
	}
	response, err := handle.Request(ctx, msg)
	if err != nil {
		return err
	}

	errorMessage := getPluginStringValue(response.PluginData, pluginVideoRoom, "error")
	errorCode := getPluginIntValue(p.logger, response.PluginData, pluginVideoRoom, "error_code")
	if errorMessage != "" || errorCode != 0 {
		if errorCode == 0 {
			errorCode = 500
		}
		if errorMessage == "" {
			errorMessage = "unknown error"
		}

		return &janus.ErrorMsg{
			Err: janus.ErrorData{
				Code:   int(errorCode),
				Reason: errorMessage,
			},
		}
	}

	p.logger.Printf("Unpublished remote %s for %s", p.id, remoteId)
	return nil
}
