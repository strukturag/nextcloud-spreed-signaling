/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2019 struktur AG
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
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/api"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/async/events"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/mock"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/sfu/test"
	"github.com/strukturag/nextcloud-spreed-signaling/v2/talk"
	signalingtest "github.com/strukturag/nextcloud-spreed-signaling/v2/test"
)

func TestBandwidth_Client(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	hub, _, _, server := CreateHubForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	mcu := test.NewSFU(t)
	require.NoError(mcu.Start(ctx))
	defer mcu.Stop()

	hub.SetMcu(mcu)

	client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	defer client.CloseWithBye()

	// Join room by id.
	roomId := "test-room"
	roomMsg := MustSucceed2(t, client.JoinRoom, ctx, roomId)
	require.Equal(roomId, roomMsg.Room.RoomId)

	// We will receive a "joined" event.
	client.RunUntilJoined(ctx, hello.Hello)

	// Client may not send an offer with audio and video.
	bitrate := api.BandwidthFromBits(10000)
	require.NoError(client.SendMessage(api.MessageClientMessageRecipient{
		Type:      "session",
		SessionId: hello.Hello.SessionId,
	}, api.MessageClientMessageData{
		Type:     "offer",
		Sid:      "54321",
		RoomType: "video",
		Bitrate:  bitrate,
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}))

	require.True(client.RunUntilAnswer(ctx, mock.MockSdpAnswerAudioAndVideo))

	pub := mcu.GetPublisher(hello.Hello.SessionId)
	require.NotNil(pub)
	assert.Equal(bitrate, pub.Settings().Bitrate)
}

func TestBandwidth_Backend(t *testing.T) {
	t.Parallel()

	streamTypes := []sfu.StreamType{
		sfu.StreamTypeVideo,
		sfu.StreamTypeScreen,
	}

	for _, streamType := range streamTypes {
		t.Run(string(streamType), func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)

			hub, _, _, server := CreateHubWithMultipleBackendsForTest(t)

			u, err := url.Parse(server.URL + "/one")
			require.NoError(err)
			backend := hub.backend.GetBackend(u)
			require.NotNil(backend, "Could not get backend")

			backend.SetMaxScreenBitrate(1000)
			backend.SetMaxStreamBitrate(2000)

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()

			mcu := test.NewSFU(t)
			require.NoError(mcu.Start(ctx))
			defer mcu.Stop()

			hub.SetMcu(mcu)

			client := NewTestClient(t, server, hub)
			defer client.CloseWithBye()

			params := TestBackendClientAuthParams{
				UserId: testDefaultUserId,
			}
			require.NoError(client.SendHelloParams(server.URL+"/one", api.HelloVersionV1, "client", nil, params))

			hello := MustSucceed1(t, client.RunUntilHello, ctx)

			// Join room by id.
			roomId := "test-room"
			roomMsg := MustSucceed2(t, client.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)

			// We will receive a "joined" event.
			require.True(client.RunUntilJoined(ctx, hello.Hello))

			// Client may not send an offer with audio and video.
			bitrate := api.BandwidthFromBits(10000)
			require.NoError(client.SendMessage(api.MessageClientMessageRecipient{
				Type:      "session",
				SessionId: hello.Hello.SessionId,
			}, api.MessageClientMessageData{
				Type:     "offer",
				Sid:      "54321",
				RoomType: string(streamType),
				Bitrate:  bitrate,
				Payload: api.StringMap{
					"sdp": mock.MockSdpOfferAudioAndVideo,
				},
			}))

			require.True(client.RunUntilAnswer(ctx, mock.MockSdpAnswerAudioAndVideo))

			pub := mcu.GetPublisher(hello.Hello.SessionId)
			require.NotNil(pub, "Could not find publisher")

			var expectBitrate api.Bandwidth
			if streamType == sfu.StreamTypeVideo {
				expectBitrate = backend.MaxStreamBitrate()
			} else {
				expectBitrate = backend.MaxScreenBitrate()
			}
			assert.Equal(expectBitrate, pub.Settings().Bitrate)
		})
	}
}

func TestFeatureChatRelay(t *testing.T) {
	t.Parallel()

	testFunc := func(feature bool) func(t *testing.T) {
		return func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			hub, _, _, server := CreateHubForTest(t)

			client := NewTestClient(t, server, hub)
			defer client.CloseWithBye()
			var features []string
			if feature {
				features = append(features, api.ClientFeatureChatRelay)
			}
			require.NoError(client.SendHelloClientWithFeatures(testDefaultUserId, features))

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()

			hello := MustSucceed1(t, client.RunUntilHello, ctx)

			roomId := "test-room"
			roomMsg := MustSucceed2(t, client.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)

			client.RunUntilJoined(ctx, hello.Hello)

			room := hub.getRoom(roomId)
			require.NotNil(room)

			chatComment := api.StringMap{
				"foo": "bar",
				"baz": true,
				"lala": map[string]any{
					"one": "eins",
				},
				"token": roomId,
			}
			message := api.StringMap{
				"type": "chat",
				"chat": api.StringMap{
					"refresh": true,
					"comment": chatComment,
				},
			}
			data, err := json.Marshal(message)
			require.NoError(err)

			// Simulate request from the backend.
			room.processAsyncMessage(&events.AsyncMessage{
				Type: "room",
				Room: &talk.BackendServerRoomRequest{
					Type: "message",
					Message: &talk.BackendRoomMessageRequest{
						Data: data,
					},
				},
			})

			if msg, ok := client.RunUntilRoomMessage(ctx); ok {
				assert.Equal(roomId, msg.RoomId)
				var data api.StringMap
				if err := json.Unmarshal(msg.Data, &data); assert.NoError(err) {
					assert.Equal("chat", data["type"], "invalid type entry in %+v", data)
					if chat, found := api.GetStringMapEntry[map[string]any](data, "chat"); assert.True(found, "chat entry is missing in %+v", data) {
						if feature {
							assert.EqualValues(chatComment, chat["comment"])
							_, found := chat["refresh"]
							assert.False(found, "refresh should not be included")
						} else {
							assert.Equal(true, chat["refresh"])
							_, found := chat["comment"]
							assert.False(found, "the comment should not be included")
						}
					}
				}
			}

			chatComment2 := api.StringMap{
				"hello": "world",
			}
			message2 := api.StringMap{
				"type": "chat",
				"chat": api.StringMap{
					"refresh": true,
					"comments": []api.StringMap{
						chatComment,
						chatComment2,
					},
				},
			}
			data2, err := json.Marshal(message2)
			require.NoError(err)

			// Simulate request from the backend.
			room.processAsyncMessage(&events.AsyncMessage{
				Type: "room",
				Room: &talk.BackendServerRoomRequest{
					Type: "message",
					Message: &talk.BackendRoomMessageRequest{
						Data: data2,
					},
				},
			})

			if msg, ok := client.RunUntilRoomMessage(ctx); ok {
				assert.Equal(roomId, msg.RoomId)
				var data api.StringMap
				if err := json.Unmarshal(msg.Data, &data); assert.NoError(err) {
					assert.Equal("chat", data["type"], "invalid type entry in %+v", data)
					if chat, found := api.GetStringMapEntry[map[string]any](data, "chat"); assert.True(found, "chat entry is missing in %+v", data) {
						if feature {
							assert.EqualValues(chatComment, chat["comment"])
							_, found := chat["refresh"]
							assert.False(found, "refresh should not be included")

							// A second message with the second comment will be sent
							if msg, ok := client.RunUntilRoomMessage(ctx); ok {
								assert.Equal(roomId, msg.RoomId)

								if err := json.Unmarshal(msg.Data, &data); assert.NoError(err) {
									assert.Equal("chat", data["type"], "invalid type entry in %+v", data)
									if chat, found := api.GetStringMapEntry[map[string]any](data, "chat"); assert.True(found, "chat entry is missing in %+v", data) {
										assert.EqualValues(chatComment2, chat["comment"])
										_, found := chat["refresh"]
										assert.False(found, "refresh should not be included")
									}
								}
							}
						} else {
							// Only a single refresh will be sent
							assert.Equal(true, chat["refresh"])
							_, found := chat["comment"]
							assert.False(found, "the comment should not be included")

							ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
							defer cancel2()

							client.RunUntilErrorIs(ctx2, context.DeadlineExceeded)
						}
					}
				}
			}
		}
	}

	t.Run("without-chat-relay", testFunc(false)) // nolint:paralleltest
	t.Run("with-chat-relay", testFunc(true))     // nolint:paralleltest
}

func TestFeatureChatRelayFederation(t *testing.T) {
	t.Parallel()

	var testFunc = func(feature bool) func(t *testing.T) {
		return func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)

			hub1, hub2, server1, server2 := CreateClusteredHubsForTest(t)

			localFeatures := []string{
				api.ClientFeatureChatRelay,
			}
			var federatedFeatures []string
			if feature {
				federatedFeatures = append(federatedFeatures, api.ClientFeatureChatRelay)
			}

			client1 := NewTestClient(t, server1, hub1)
			defer client1.CloseWithBye()
			require.NoError(client1.SendHelloClientWithFeatures(testDefaultUserId+"1", localFeatures))

			client2 := NewTestClient(t, server2, hub2)
			defer client2.CloseWithBye()
			require.NoError(client2.SendHelloClientWithFeatures(testDefaultUserId+"2", federatedFeatures))

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()

			hello1 := MustSucceed1(t, client1.RunUntilHello, ctx)
			hello2 := MustSucceed1(t, client2.RunUntilHello, ctx)

			roomId := "test-room"
			federatedRoomId := roomId + "@federated"
			room1 := MustSucceed2(t, client1.JoinRoom, ctx, roomId)
			require.Equal(roomId, room1.Room.RoomId)

			client1.RunUntilJoined(ctx, hello1.Hello)

			now := time.Now()
			userdata := api.StringMap{
				"displayname": "Federated user",
				"actorType":   "federated_users",
				"actorId":     "the-federated-user-id",
			}
			token, err := client1.CreateHelloV2TokenWithUserdata(testDefaultUserId+"2", now, now.Add(time.Minute), userdata)
			require.NoError(err)

			msg := &api.ClientMessage{
				Id:   "join-room-fed",
				Type: "room",
				Room: &api.RoomClientMessage{
					RoomId:    federatedRoomId,
					SessionId: api.RoomSessionId(fmt.Sprintf("%s-%s", federatedRoomId, hello2.Hello.SessionId)),
					Federation: &api.RoomFederationMessage{
						SignalingUrl: server1.URL,
						NextcloudUrl: server1.URL,
						RoomId:       roomId,
						Token:        token,
					},
				},
			}
			require.NoError(client2.WriteJSON(msg))

			if message, ok := client2.RunUntilMessage(ctx); ok {
				assert.Equal(msg.Id, message.Id)
				require.Equal("room", message.Type)
				require.Equal(federatedRoomId, message.Room.RoomId)
			}

			// The client1 will see the remote session id for client2.
			var remoteSessionId api.PublicSessionId
			if message, ok := client1.RunUntilMessage(ctx); ok {
				client1.checkSingleMessageJoined(message)
				evt := message.Event.Join[0]
				remoteSessionId = evt.SessionId
				assert.NotEqual(hello2.Hello.SessionId, remoteSessionId)
				assert.Equal(hello2.Hello.UserId, evt.UserId)
				assert.True(evt.Federated)
			}

			// The client2 will see its own session id, not the one from the remote server.
			client2.RunUntilJoined(ctx, hello1.Hello, hello2.Hello)

			room := hub1.getRoom(roomId)
			require.NotNil(room)

			chatComment := map[string]any{
				"token":             roomId,
				"actorId":           hello1.Hello.UserId,
				"actorType":         "users",
				"lastEditActorId":   hello1.Hello.UserId,
				"lastEditActorType": "users",
				"parent": map[string]any{
					"actorId":           hello1.Hello.UserId,
					"actorType":         "users",
					"lastEditActorId":   hello1.Hello.UserId,
					"lastEditActorType": "users",
				},
				"messageParameters": map[string]map[string]any{
					"mention-local-user": {
						"type": "user",
						"id":   hello1.Hello.UserId,
						"name": "User 1",
					},
					"mention-remote-user": {
						"type":       "user",
						"id":         hello2.Hello.UserId,
						"name":       "User 2",
						"mention-id": "federated_user/" + hello2.Hello.UserId + "@" + getCloudUrl(server2.URL),
						"server":     server2.URL,
					},
					"mention-call": {
						"type": "call",
						"id":   roomId,
					},
				},
			}
			federatedChatComment := map[string]any{
				"token":             federatedRoomId,
				"actorId":           hello1.Hello.UserId + "@" + getCloudUrl(server1.URL),
				"actorType":         "federated_users",
				"lastEditActorId":   hello1.Hello.UserId + "@" + getCloudUrl(server1.URL),
				"lastEditActorType": "federated_users",
				"parent": map[string]any{
					"actorId":           hello1.Hello.UserId + "@" + getCloudUrl(server1.URL),
					"actorType":         "federated_users",
					"lastEditActorId":   hello1.Hello.UserId + "@" + getCloudUrl(server1.URL),
					"lastEditActorType": "federated_users",
				},
				"messageParameters": map[string]map[string]any{
					"mention-local-user": {
						"type":       "user",
						"id":         hello1.Hello.UserId,
						"mention-id": hello1.Hello.UserId,
						"name":       "User 1",
						"server":     server1.URL,
					},
					"mention-remote-user": {
						"type":       "user",
						"id":         hello2.Hello.UserId,
						"name":       "User 2",
						"mention-id": "federated_user/" + hello2.Hello.UserId + "@" + getCloudUrl(server2.URL),
					},
					"mention-call": {
						"type": "call",
						"id":   federatedRoomId,
					},
				},
			}
			message := api.StringMap{
				"type": "chat",
				"chat": api.StringMap{
					"refresh": true,
					"comment": chatComment,
				},
			}
			data, err := json.Marshal(message)
			require.NoError(err)

			// Simulate request from the backend.
			room.processAsyncMessage(&events.AsyncMessage{
				Type: "room",
				Room: &talk.BackendServerRoomRequest{
					Type: "message",
					Message: &talk.BackendRoomMessageRequest{
						Data: data,
					},
				},
			})

			// The first client will receive the message for the local room (always including the actual message).
			if msg, ok := client1.RunUntilRoomMessage(ctx); ok {
				assert.Equal(roomId, msg.RoomId)
				var data api.StringMap
				if err := json.Unmarshal(msg.Data, &data); assert.NoError(err) {
					assert.Equal("chat", data["type"], "invalid type entry in %+v", data)
					if chat, found := api.GetStringMapEntry[map[string]any](data, "chat"); assert.True(found, "chat entry is missing in %+v", data) {
						AssertEqualSerialized(t, chatComment, chat["comment"])
						_, found := chat["refresh"]
						assert.False(found, "refresh should not be included")
					}
				}
			}

			// The second client will receive the message from the federated room (either as refresh or with the message).
			if msg, ok := client2.RunUntilRoomMessage(ctx); ok {
				assert.Equal(federatedRoomId, msg.RoomId)
				var data api.StringMap
				if err := json.Unmarshal(msg.Data, &data); assert.NoError(err) {
					assert.Equal("chat", data["type"], "invalid type entry in %+v", data)
					if chat, found := api.GetStringMapEntry[map[string]any](data, "chat"); assert.True(found, "chat entry is missing in %+v", data) {
						if feature {
							AssertEqualSerialized(t, federatedChatComment, chat["comment"])
							_, found := chat["refresh"]
							assert.False(found, "refresh should not be included")
						} else {
							assert.Equal(true, chat["refresh"])
							_, found := chat["comment"]
							assert.False(found, "the comment should not be included")
						}
					}
				}
			}

			chatComment2 := api.StringMap{
				"hello": "world",
			}
			message2 := api.StringMap{
				"type": "chat",
				"chat": api.StringMap{
					"refresh": true,
					"comments": []api.StringMap{
						chatComment,
						chatComment2,
					},
				},
			}
			data2, err := json.Marshal(message2)
			require.NoError(err)

			// Simulate request from the backend.
			room.processAsyncMessage(&events.AsyncMessage{
				Type: "room",
				Room: &talk.BackendServerRoomRequest{
					Type: "message",
					Message: &talk.BackendRoomMessageRequest{
						Data: data2,
					},
				},
			})

			// The first client will receive the message for the local room (always including the actual message).
			if msg, ok := client1.RunUntilRoomMessage(ctx); ok {
				assert.Equal(roomId, msg.RoomId)
				var data api.StringMap
				if err := json.Unmarshal(msg.Data, &data); assert.NoError(err) {
					assert.Equal("chat", data["type"], "invalid type entry in %+v", data)
					if chat, found := api.GetStringMapEntry[map[string]any](data, "chat"); assert.True(found, "chat entry is missing in %+v", data) {
						AssertEqualSerialized(t, chatComment, chat["comment"])
						_, found := chat["refresh"]
						assert.False(found, "refresh should not be included")
					}
				}
			}
			// A second message with the second comment will be sent
			if msg, ok := client1.RunUntilRoomMessage(ctx); ok {
				assert.Equal(roomId, msg.RoomId)
				var data api.StringMap
				if err := json.Unmarshal(msg.Data, &data); assert.NoError(err) {
					assert.Equal("chat", data["type"], "invalid type entry in %+v", data)
					if chat, found := api.GetStringMapEntry[map[string]any](data, "chat"); assert.True(found, "chat entry is missing in %+v", data) {
						assert.EqualValues(chatComment2, chat["comment"])
						_, found := chat["refresh"]
						assert.False(found, "refresh should not be included")
					}
				}
			}

			// The second client will receive the message from the federated room (either as refresh or with the message).
			if msg, ok := client2.RunUntilRoomMessage(ctx); ok {
				assert.Equal(federatedRoomId, msg.RoomId)
				var data api.StringMap
				if err := json.Unmarshal(msg.Data, &data); assert.NoError(err) {
					assert.Equal("chat", data["type"], "invalid type entry in %+v", data)
					if chat, found := api.GetStringMapEntry[map[string]any](data, "chat"); assert.True(found, "chat entry is missing in %+v", data) {
						if feature {
							AssertEqualSerialized(t, federatedChatComment, chat["comment"])
							_, found := chat["refresh"]
							assert.False(found, "refresh should not be included")

							// A second message with the second comment will be sent
							if msg, ok := client2.RunUntilRoomMessage(ctx); ok {
								assert.Equal(federatedRoomId, msg.RoomId)
								if err := json.Unmarshal(msg.Data, &data); assert.NoError(err) {
									assert.Equal("chat", data["type"], "invalid type entry in %+v", data)
									if chat, found := api.GetStringMapEntry[map[string]any](data, "chat"); assert.True(found, "chat entry is missing in %+v", data) {
										assert.EqualValues(chatComment2, chat["comment"])
										_, found := chat["refresh"]
										assert.False(found, "refresh should not be included")
									}
								}
							}
						} else {
							// Only a single refresh will be sent
							assert.Equal(true, chat["refresh"])
							_, found := chat["comment"]
							assert.False(found, "the comment should not be included")

							ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
							defer cancel2()

							client2.RunUntilErrorIs(ctx2, context.DeadlineExceeded)
						}
					}
				}
			}
		}
	}

	t.Run("without-chat-relay", testFunc(false)) // nolint:paralleltest
	t.Run("with-chat-relay", testFunc(true))     // nolint:paralleltest
}

func TestPermissionHideDisplayNames(t *testing.T) {
	t.Parallel()

	testFunc := func(permission bool) func(t *testing.T) {
		return func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			hub, _, _, server := CreateHubForTest(t)

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()

			client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
			defer client.CloseWithBye()

			roomId := "test-room"
			roomMsg := MustSucceed2(t, client.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)

			client.RunUntilJoined(ctx, hello.Hello)

			room := hub.getRoom(roomId)
			require.NotNil(room)

			if permission {
				session := hub.GetSessionByPublicId(hello.Hello.SessionId).(*ClientSession)
				require.NotNil(session, "Session %s does not exist", hello.Hello.SessionId)

				// Client may not receive display names.
				session.SetPermissions([]api.Permission{api.PERMISSION_HIDE_DISPLAYNAMES})
			}

			chatComment := api.StringMap{
				"actorDisplayName": "John Doe",
				"baz":              true,
				"lala": map[string]any{
					"one": "eins",
				},
			}
			message := api.StringMap{
				"type": "chat",
				"chat": api.StringMap{
					"comment": chatComment,
				},
			}
			data, err := json.Marshal(message)
			require.NoError(err)

			// Simulate request from the backend.
			room.processAsyncMessage(&events.AsyncMessage{
				Type: "room",
				Room: &talk.BackendServerRoomRequest{
					Type: "message",
					Message: &talk.BackendRoomMessageRequest{
						Data: data,
					},
				},
			})

			if msg, ok := client.RunUntilRoomMessage(ctx); ok {
				assert.Equal(roomId, msg.RoomId)
				var data api.StringMap
				if err := json.Unmarshal(msg.Data, &data); assert.NoError(err) {
					assert.Equal("chat", data["type"], "invalid type entry in %+v", data)
					if chat, found := api.GetStringMapEntry[map[string]any](data, "chat"); assert.True(found, "chat entry is missing in %+v", data) {
						comment, found := chat["comment"]
						if assert.True(found, "comment is missing in %+v", chat) {
							if permission {
								displayName, found := comment.(map[string]any)["actorDisplayName"]
								assert.True(!found || displayName == "", "the display name should not be included in %+v", comment)
							} else {
								displayName, found := comment.(map[string]any)["actorDisplayName"]
								assert.True(found && displayName != "", "the display name should be included in %+v", comment)
							}
						}
					}
				}

				client2, hello2 := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId+"2")
				defer client2.CloseWithBye()

				roomMsg2 := MustSucceed2(t, client2.JoinRoom, ctx, roomId)
				require.Equal(roomId, roomMsg2.Room.RoomId)

				client.RunUntilJoined(ctx, hello2.Hello)
				client2.RunUntilJoined(ctx, hello.Hello, hello2.Hello)

				recipient1 := api.MessageClientMessageRecipient{
					Type:      "session",
					SessionId: hello.Hello.SessionId,
				}
				data1 := api.StringMap{
					"type":    "nickChanged",
					"message": "from-1-to-2",
				}
				client2.SendMessage(recipient1, data1) // nolint
				if permission {
					// Receivers might use JSON decoders that behave differently
					// with regards to case-sensitivity of keys or duplicate keys.
					client2.SendMessage(recipient1, json.RawMessage(`{"type":"nickChanged","Type":"other","message":"from-1-to-2"}`)) // nolint
					client2.SendMessage(recipient1, json.RawMessage(`{"type":"nickChanged","type":"other","message":"from-1-to-2"}`)) // nolint

					ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
					defer cancel2()

					client.RunUntilErrorIs(ctx2, context.DeadlineExceeded)
				} else {
					var payload2 api.StringMap
					if ok := checkReceiveClientMessage(ctx, t, client, "session", hello2.Hello, &payload2); ok {
						assert.Equal(data1, payload2)
					}
				}
			}
		}
	}

	t.Run("without-hide-displaynames", testFunc(false)) // nolint:paralleltest
	t.Run("with-hide-displaynames", testFunc(true))     // nolint:paralleltest
}

func Test_ClientSessionPublisherEvents(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	hub, _, _, server := CreateHubForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	mcu := test.NewSFU(t)
	require.NoError(mcu.Start(ctx))
	defer mcu.Stop()

	hub.SetMcu(mcu)

	client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	defer client.CloseWithBye()

	roomId := "test-room"
	roomMsg := MustSucceed2(t, client.JoinRoom, ctx, roomId)
	require.Equal(roomId, roomMsg.Room.RoomId)

	client.RunUntilJoined(ctx, hello.Hello)

	room := hub.getRoom(roomId)
	require.NotNil(room)

	session := hub.GetSessionByPublicId(hello.Hello.SessionId).(*ClientSession)
	require.NotNil(session, "Session %s does not exist", hello.Hello.SessionId)

	require.NoError(client.SendMessage(api.MessageClientMessageRecipient{
		Type:      "session",
		SessionId: hello.Hello.SessionId,
	}, api.MessageClientMessageData{
		Type:     "offer",
		Sid:      "54321",
		RoomType: string(sfu.StreamTypeVideo),
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}))

	require.True(client.RunUntilAnswer(ctx, mock.MockSdpAnswerAudioAndVideo))

	pub := mcu.GetPublisher(hello.Hello.SessionId)
	require.NotNil(pub)

	assert.Equal(pub, session.GetPublisher(sfu.StreamTypeVideo))
	session.OnIceCandidate(pub, "test-candidate")

	if message, ok := client.RunUntilMessage(ctx); ok {
		assert.Equal("message", message.Type)
		if msg := message.Message; assert.NotNil(msg) {
			if sender := msg.Sender; assert.NotNil(sender) {
				assert.Equal("session", sender.Type)
				assert.Equal(hello.Hello.SessionId, sender.SessionId)
			}
			var ao api.AnswerOfferMessage
			if assert.NoError(json.Unmarshal(msg.Data, &ao)) {
				assert.Equal(hello.Hello.SessionId, ao.From)
				assert.Equal(hello.Hello.SessionId, ao.To)
				assert.Equal("candidate", ao.Type)
				assert.EqualValues(sfu.StreamTypeVideo, ao.RoomType)
				assert.Equal("test-candidate", ao.Payload["candidate"])
			}
		}
	}

	// No-op
	session.OnIceCompleted(pub)

	session.PublisherClosed(pub)
	assert.Nil(session.GetPublisher(sfu.StreamTypeVideo))
}

func Test_ClientSessionSubscriberEvents(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	hub, _, _, server := CreateHubForTest(t)
	hub.allowSubscribeAnyStream = true

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	mcu := test.NewSFU(t)
	require.NoError(mcu.Start(ctx))
	defer mcu.Stop()

	hub.SetMcu(mcu)

	client1, hello1 := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId+"1")
	defer client1.CloseWithBye()
	client2, hello2 := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId+"2")
	defer client2.CloseWithBye()

	roomId := "test-room"
	roomMsg := MustSucceed2(t, client1.JoinRoom, ctx, roomId)
	require.Equal(roomId, roomMsg.Room.RoomId)
	roomMsg = MustSucceed2(t, client2.JoinRoom, ctx, roomId)
	require.Equal(roomId, roomMsg.Room.RoomId)

	WaitForUsersJoined(ctx, t, client1, hello1, client2, hello2)

	room := hub.getRoom(roomId)
	require.NotNil(room)

	session1 := hub.GetSessionByPublicId(hello1.Hello.SessionId).(*ClientSession)
	require.NotNil(session1, "Session %s does not exist", hello1.Hello.SessionId)
	session2 := hub.GetSessionByPublicId(hello2.Hello.SessionId).(*ClientSession)
	require.NotNil(session2, "Session %s does not exist", hello2.Hello.SessionId)

	require.NoError(client1.SendMessage(api.MessageClientMessageRecipient{
		Type:      "session",
		SessionId: hello1.Hello.SessionId,
	}, api.MessageClientMessageData{
		Type:     "offer",
		Sid:      "54321",
		RoomType: string(sfu.StreamTypeVideo),
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}))

	require.True(client1.RunUntilAnswer(ctx, mock.MockSdpAnswerAudioAndVideo))

	require.NoError(client2.SendMessage(api.MessageClientMessageRecipient{
		Type:      "session",
		SessionId: hello1.Hello.SessionId,
	}, api.MessageClientMessageData{
		Type:     "requestoffer",
		Sid:      "54321",
		RoomType: string(sfu.StreamTypeVideo),
	}))

	require.True(client2.RunUntilOffer(ctx, mock.MockSdpOfferAudioAndVideo))

	sub := mcu.GetSubscriber(hello1.Hello.SessionId, sfu.StreamTypeVideo)
	require.NotNil(sub)

	assert.Equal(sub, session2.GetSubscriber(hello1.Hello.SessionId, sfu.StreamTypeVideo))
	session2.OnIceCandidate(sub, "test-candidate")

	if message, ok := client2.RunUntilMessage(ctx); ok {
		assert.Equal("message", message.Type)
		if msg := message.Message; assert.NotNil(msg) {
			if sender := msg.Sender; assert.NotNil(sender) {
				assert.Equal("session", sender.Type)
				assert.Equal(hello1.Hello.SessionId, sender.SessionId)
			}
			var ao api.AnswerOfferMessage
			if assert.NoError(json.Unmarshal(msg.Data, &ao)) {
				assert.Equal(hello1.Hello.SessionId, ao.From)
				assert.Equal(hello2.Hello.SessionId, ao.To)
				assert.Equal("candidate", ao.Type)
				assert.EqualValues(sfu.StreamTypeVideo, ao.RoomType)
				assert.Equal("test-candidate", ao.Payload["candidate"])
			}
		}
	}

	// No-op
	session2.OnIceCompleted(sub)

	session2.OnUpdateOffer(sub, api.StringMap{
		"type": "offer",
		"sdp":  mock.MockSdpOfferAudioOnly,
	})

	require.True(client2.RunUntilOffer(ctx, mock.MockSdpOfferAudioOnly))

	session2.SubscriberClosed(sub)
	assert.Nil(session2.GetSubscriber(hello1.Hello.SessionId, sfu.StreamTypeVideo))
}

type blockingPublisherSFU struct {
	*test.SFU

	created atomic.Int32
	// Receives an error (or nil) for each publisher to create.
	results chan error
}

func (m *blockingPublisherSFU) NewPublisher(ctx context.Context, listener sfu.Listener, id api.PublicSessionId, sid string, streamType sfu.StreamType, settings sfu.NewPublisherSettings, initiator sfu.Initiator) (sfu.Publisher, error) {
	m.created.Add(1)
	select {
	case err := <-m.results:
		if err != nil {
			return nil, err
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	return m.SFU.NewPublisher(ctx, listener, id, sid, streamType, settings, initiator)
}

func TestClientSession_GetOrCreatePublisherConcurrent(t *testing.T) {
	t.Parallel()

	for _, failFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("failFirst=%t", failFirst), func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			hub, _, _, server := CreateHubForTest(t)

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()

			mcu := &blockingPublisherSFU{
				SFU:     test.NewSFU(t),
				results: make(chan error),
			}

			client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
			defer client.CloseWithBye()

			roomId := "test-room"
			roomMsg := MustSucceed2(t, client.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)
			client.RunUntilJoined(ctx, hello.Hello)

			session, ok := hub.GetSessionByPublicId(hello.Hello.SessionId).(*ClientSession)
			require.True(ok)

			data := &api.MessageClientMessageData{
				Sid:      "12345",
				RoomType: string(sfu.StreamTypeVideo),
			}

			// Create publishers concurrently, only one must be created at a time.
			const count = 3
			publishers := make(chan sfu.Publisher, count)
			var failed atomic.Int32
			var wg sync.WaitGroup
			for range count {
				wg.Go(func() {
					if pub, err := session.GetOrCreatePublisher(ctx, mcu, sfu.StreamTypeVideo, data); err != nil {
						failed.Add(1)
					} else {
						publishers <- pub
					}
				})
			}

			assert.Eventually(func() bool {
				return mcu.created.Load() == 1
			}, testTimeout, time.Millisecond)
			if !assert.Never(func() bool {
				return mcu.created.Load() > 1
			}, 100*time.Millisecond, time.Millisecond, "only one publisher must be created at a time") {
				// Don't block until the timeout.
				cancel()
				wg.Wait()
				return
			}

			if failFirst {
				// One of the waiting requests creates the publisher if the first failed.
				mcu.results <- errors.New("failed")
				assert.Eventually(func() bool {
					return mcu.created.Load() == 2
				}, testTimeout, time.Millisecond)
			}
			mcu.results <- nil
			wg.Wait()
			close(publishers)

			expected := int32(1)
			if failFirst {
				expected = 2
			}
			assert.Equal(expected, mcu.created.Load())

			// Only the failed request doesn't return a publisher.
			var received []sfu.Publisher
			for pub := range publishers {
				received = append(received, pub)
			}
			if failFirst {
				assert.EqualValues(1, failed.Load())
				require.Len(received, count-1)
			} else {
				assert.EqualValues(0, failed.Load())
				require.Len(received, count)
			}
			for _, pub := range received {
				assert.Same(received[0], pub)
			}
			assert.Same(received[0], session.GetPublisher(sfu.StreamTypeVideo))
		})
	}
}

func TestClientSession_PublishRequiresRoom(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	hub, _, _, server := CreateHubForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	mcu := test.NewSFU(t)
	require.NoError(mcu.Start(ctx))
	defer mcu.Stop()

	hub.SetMcu(mcu)

	client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	defer client.CloseWithBye()

	recipient := api.MessageClientMessageRecipient{
		Type:      "session",
		SessionId: hello.Hello.SessionId,
	}
	offer := api.MessageClientMessageData{
		Type:     "offer",
		Sid:      "54321",
		RoomType: string(sfu.StreamTypeVideo),
		Payload: api.StringMap{
			"sdp": mock.MockSdpOfferAudioAndVideo,
		},
	}

	// Sessions that are not in a room may not publish.
	require.NoError(client.SendMessage(recipient, offer))
	msg := MustSucceed1(t, client.RunUntilMessage, ctx)
	require.True(checkMessageError(t, msg, "not_allowed"))
	assert.Nil(mcu.GetPublisher(hello.Hello.SessionId))

	session, ok := hub.GetSessionByPublicId(hello.Hello.SessionId).(*ClientSession)
	require.True(ok)
	assert.Nil(session.GetPublisher(sfu.StreamTypeVideo))

	roomId := "test-room"
	roomMsg := MustSucceed2(t, client.JoinRoom, ctx, roomId)
	require.Equal(roomId, roomMsg.Room.RoomId)
	client.RunUntilJoined(ctx, hello.Hello)

	// Publishing is possible after joining the room.
	require.NoError(client.SendMessage(recipient, offer))
	require.True(client.RunUntilAnswer(ctx, mock.MockSdpAnswerAudioAndVideo))
	assert.NotNil(session.GetPublisher(sfu.StreamTypeVideo))
}

func TestClientSession_LeaveRoomWhileCreatingPublisher(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	hub, _, _, server := CreateHubForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	mcu := &blockingPublisherSFU{
		SFU:     test.NewSFU(t),
		results: make(chan error),
	}

	client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	defer client.CloseWithBye()

	roomId := "test-room"
	roomMsg := MustSucceed2(t, client.JoinRoom, ctx, roomId)
	require.Equal(roomId, roomMsg.Room.RoomId)
	client.RunUntilJoined(ctx, hello.Hello)

	session, ok := hub.GetSessionByPublicId(hello.Hello.SessionId).(*ClientSession)
	require.True(ok)

	data := &api.MessageClientMessageData{
		Sid:      "12345",
		RoomType: string(sfu.StreamTypeVideo),
	}

	type result struct {
		publisher sfu.Publisher
		err       error
	}
	results := make(chan result, 1)
	go func() {
		pub, err := session.GetOrCreatePublisher(ctx, mcu, sfu.StreamTypeVideo, data)
		results <- result{pub, err}
	}()

	assert.Eventually(func() bool {
		return mcu.created.Load() == 1
	}, testTimeout, time.Millisecond)

	// Leave the room while the publisher is being created.
	roomMsg = MustSucceed2(t, client.JoinRoom, ctx, "")
	require.Empty(roomMsg.Room.RoomId)
	require.Nil(session.GetRoom())

	mcu.results <- nil
	res := <-results
	require.ErrorIs(res.err, ErrNotInRoom)
	assert.Nil(res.publisher)
	assert.Nil(session.GetPublisher(sfu.StreamTypeVideo))

	// The publisher that was created in the meantime has been closed.
	if pub := mcu.GetPublisher(hello.Hello.SessionId); assert.NotNil(pub) {
		assert.Eventually(pub.IsClosed, testTimeout, time.Millisecond)
	}
}

func TestClientSession_ChangesWhileCreatingPublisher(t *testing.T) {
	t.Parallel()

	testcases := map[string]struct {
		change func(t *testing.T, session *ClientSession)
		check  func(t *testing.T, err error)
	}{
		"leaveCall": {
			change: func(t *testing.T, session *ClientSession) {
				session.leaveCall(session.GetRoom())
			},
			check: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, ErrMediaReleased)
			},
		},
		"permissionRevoked": {
			change: func(t *testing.T, session *ClientSession) {
				session.SetPermissions(nil)
			},
			check: func(t *testing.T, err error) {
				var permErr *PermissionError
				if assert.ErrorAs(t, err, &permErr) {
					assert.Equal(t, api.PERMISSION_MAY_PUBLISH_SCREEN, permErr.permission)
				}
			},
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			hub, _, _, server := CreateHubForTest(t)

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()

			mcu := &blockingPublisherSFU{
				SFU:     test.NewSFU(t),
				results: make(chan error),
			}

			client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
			defer client.CloseWithBye()

			roomId := "test-room"
			roomMsg := MustSucceed2(t, client.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)
			client.RunUntilJoined(ctx, hello.Hello)

			session, ok := hub.GetSessionByPublicId(hello.Hello.SessionId).(*ClientSession)
			require.True(ok)
			session.SetPermissions([]api.Permission{api.PERMISSION_MAY_PUBLISH_SCREEN})

			data := &api.MessageClientMessageData{
				Sid:      "12345",
				RoomType: string(sfu.StreamTypeScreen),
			}

			type result struct {
				publisher sfu.Publisher
				err       error
			}
			results := make(chan result, 1)
			go func() {
				pub, err := session.GetOrCreatePublisher(ctx, mcu, sfu.StreamTypeScreen, data)
				results <- result{pub, err}
			}()

			assert.Eventually(func() bool {
				return mcu.created.Load() == 1
			}, testTimeout, time.Millisecond)

			tc.change(t, session)

			mcu.results <- nil
			res := <-results
			tc.check(t, res.err)
			assert.Nil(res.publisher)
			assert.Nil(session.GetPublisher(sfu.StreamTypeScreen))

			// The publisher that was created in the meantime has been closed.
			if pub := mcu.GetPublisher(hello.Hello.SessionId); assert.NotNil(pub) {
				assert.Eventually(pub.IsClosed, testTimeout, time.Millisecond)
			}
		})
	}
}

type blockingSubscriberSFU struct {
	*test.SFU

	created atomic.Int32
	// Receives an error (or nil) for each subscriber to create.
	results chan error
}

func (m *blockingSubscriberSFU) NewSubscriber(ctx context.Context, listener sfu.Listener, publisher api.PublicSessionId, streamType sfu.StreamType, initiator sfu.Initiator) (sfu.Subscriber, error) {
	m.created.Add(1)
	select {
	case err := <-m.results:
		if err != nil {
			return nil, err
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	return m.SFU.NewSubscriber(ctx, listener, publisher, streamType, initiator)
}

func TestClientSession_ChangesWhileCreatingSubscriber(t *testing.T) {
	t.Parallel()

	testcases := map[string]struct {
		change func(t *testing.T, client *TestClient, session *ClientSession)
		err    error
	}{
		"leaveRoom": {
			change: func(t *testing.T, client *TestClient, session *ClientSession) {
				ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
				defer cancel()

				roomMsg := MustSucceed2(t, client.JoinRoom, ctx, "")
				require.Empty(t, roomMsg.Room.RoomId)
				require.Nil(t, session.GetRoom())
			},
			err: ErrNotInRoom,
		},
		"leaveCall": {
			change: func(t *testing.T, client *TestClient, session *ClientSession) {
				session.leaveCall(session.GetRoom())
			},
			err: ErrMediaReleased,
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			hub, _, _, server := CreateHubForTest(t)

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()

			mcu := &blockingSubscriberSFU{
				SFU:     test.NewSFU(t),
				results: make(chan error),
			}

			client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
			defer client.CloseWithBye()

			roomId := "test-room"
			roomMsg := MustSucceed2(t, client.JoinRoom, ctx, roomId)
			require.Equal(roomId, roomMsg.Room.RoomId)
			client.RunUntilJoined(ctx, hello.Hello)

			session, ok := hub.GetSessionByPublicId(hello.Hello.SessionId).(*ClientSession)
			require.True(ok)

			publisherId := api.PublicSessionId("the-publisher")
			_, err := mcu.NewPublisher(ctx, session, publisherId, "12345", sfu.StreamTypeVideo, sfu.NewPublisherSettings{}, nil)
			require.NoError(err)

			type result struct {
				subscriber sfu.Subscriber
				err        error
			}
			results := make(chan result, 1)
			go func() {
				sub, err := session.GetOrCreateSubscriber(ctx, mcu, publisherId, sfu.StreamTypeVideo)
				results <- result{sub, err}
			}()

			assert.Eventually(func() bool {
				return mcu.created.Load() == 1
			}, testTimeout, time.Millisecond)

			tc.change(t, client, session)

			mcu.results <- nil
			res := <-results
			require.ErrorIs(res.err, tc.err)
			assert.Nil(res.subscriber)
			assert.Nil(session.GetSubscriber(publisherId, sfu.StreamTypeVideo))

			// The subscriber that was created in the meantime has been closed.
			if sub := mcu.GetSubscriber(publisherId, sfu.StreamTypeVideo); assert.NotNil(sub) {
				assert.Eventually(sub.IsClosed, testTimeout, time.Millisecond)
			}
		})
	}
}

// newLargeTestMessage returns a message with a payload of the given size.
func newLargeTestMessage(size int) *api.ServerMessage {
	data := json.RawMessage(`"` + strings.Repeat("x", size) + `"`)
	return &api.ServerMessage{
		Type: "message",
		Message: &api.MessageServerMessage{
			Sender: &api.MessageServerMessageSender{
				Type:      "session",
				SessionId: "the-sender",
			},
			Data: data,
		},
	}
}

func waitForSessionRemoved(ctx context.Context, t *testing.T, hub *Hub, sessionId api.PublicSessionId) {
	t.Helper()
	for hub.GetSessionByPublicId(sessionId) != nil {
		require.NoError(t, ctx.Err())
		time.Sleep(time.Millisecond)
	}
}

func TestClientSession_MaxPendingMessages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	hub, _, _, server := CreateHubForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	session, ok := hub.GetSessionByPublicId(hello.Hello.SessionId).(*ClientSession)
	require.True(ok)

	client.Close()
	require.NoError(client.WaitForClientRemoved(ctx))

	// Messages are stored while the client is disconnected.
	message := newLargeTestMessage(60 * 1024)
	count := maxPendingMessagesSize / estimateServerMessageSize(message)
	for range count {
		session.SendMessage(message)
	}
	assert.False(session.overloaded.Load())
	session.mu.Lock()
	assert.Len(session.pendingClientMessages, count)
	session.mu.Unlock()

	// The session is closed if too many messages would have to be stored.
	session.SendMessage(message)
	assert.True(session.overloaded.Load())
	session.mu.Lock()
	assert.Empty(session.pendingClientMessages)
	assert.Zero(session.pendingClientMessagesSize)
	session.mu.Unlock()

	waitForSessionRemoved(ctx, t, hub, hello.Hello.SessionId)

	client = NewTestClient(t, server, hub)
	defer client.CloseWithBye()

	require.NoError(client.SendHelloResume(hello.Hello.ResumeId))
	client.RunUntilError(ctx, "no_such_session") //nolint
}

func TestClientSession_MaxHeldMessages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	hub, _, _, server := CreateHubForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	session, ok := hub.GetSessionByPublicId(hello.Hello.SessionId).(*ClientSession)
	require.True(ok)

	session.HoldMessages("test-room")
	message := newLargeTestMessage(60 * 1024)
	count := maxPendingMessagesSize / estimateServerMessageSize(message)
	for range count {
		session.SendMessage(message)
	}
	assert.False(session.overloaded.Load())

	// The session is closed if too many messages would have to be held back.
	session.SendMessage(message)
	assert.True(session.overloaded.Load())
	session.mu.Lock()
	assert.Empty(session.heldMessages)
	assert.Zero(session.heldMessagesSize)
	session.mu.Unlock()

	if msg, ok := client.RunUntilMessage(ctx); ok {
		if checkMessageType(t, msg, "bye") {
			assert.Equal("too_many_pending_messages", msg.Bye.Reason)
		}
	}
	waitForSessionRemoved(ctx, t, hub, hello.Hello.SessionId)
}

func TestClientSession_MaxQueuedMessages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	hub, _, _, server := CreateHubForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	client, hello := NewTestClientWithHello(ctx, t, server, hub, testDefaultUserId)
	session, ok := hub.GetSessionByPublicId(hello.Hello.SessionId).(*ClientSession)
	require.True(ok)

	// Simulate a slow connection of the client.
	slow := &blockingTestClient{
		ctx:     ctx,
		blocked: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	session.mu.Lock()
	slow.ClientWithSession = session.client
	session.client = slow
	session.mu.Unlock()

	message := newLargeTestMessage(60 * 1024)
	session.QueueMessage(message)
	select {
	case <-slow.blocked:
	case <-ctx.Done():
		require.NoError(ctx.Err())
	}

	// Further messages are queued while the client is blocked until the session
	// is closed because too many messages would have to be queued.
	queued := 0
	for !session.overloaded.Load() {
		require.Less(queued, maxPendingMessagesCount, "session not closed")
		session.QueueMessage(message)
		queued++
	}
	assert.Greater(queued, 1)

	close(slow.release)
	var bye *api.ServerMessage
	received := 0
	for bye == nil {
		msg, ok := client.RunUntilMessage(ctx)
		require.True(ok)
		if msg.Type == "bye" {
			bye = msg
		} else if checkMessageType(t, msg, "message") {
			received++
		}
	}
	if assert.NotNil(bye.Bye) {
		assert.Equal("too_many_pending_messages", bye.Bye.Reason)
	}
	// Remaining queued messages are not sent once the session is closed, the
	// message that exceeded the limit was dropped.
	assert.LessOrEqual(received, queued)
	waitForSessionRemoved(ctx, t, hub, hello.Hello.SessionId)
}

func TestClientSessionWaitForPublisherCancelled(t *testing.T) {
	t.Parallel()

	session := &ClientSession{}
	session.mu.Lock()
	session.publishersCond.L = &session.mu
	session.mu.Unlock()
	signalingtest.AssertCancelledWait(t, func(ctx context.Context) {
		assert.Nil(t, session.GetOrWaitForPublisher(ctx, sfu.StreamTypeVideo))
	})
}

func TestClientSessionWaitForCreatingPublisherCancelled(t *testing.T) {
	t.Parallel()

	session := &ClientSession{
		creatingPublishers: map[sfu.StreamType]bool{
			sfu.StreamTypeVideo: true,
		},
	}
	session.mu.Lock()
	session.publishersCond.L = &session.mu
	session.mu.Unlock()
	signalingtest.AssertCancelledWait(t, func(ctx context.Context) {
		session.mu.Lock()
		defer session.mu.Unlock()

		_, found := session.waitForCreatingPublisherLocked(ctx, sfu.StreamTypeVideo)
		assert.False(t, found)
	})
}
