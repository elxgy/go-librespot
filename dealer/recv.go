package dealer

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"time"

	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
)

type messageReceiver struct {
	uriPrefixes []string
	c           chan Message
}

type Message struct {
	Uri     string
	Headers map[string]string
	Payload []byte
}

type requestReceiver struct {
	c chan Request
}

type requestState struct {
	mu       sync.Mutex
	deadline time.Time
	claimed  bool
	finished bool
	resp     chan bool
}

type Request struct {
	state        *requestState
	MessageIdent string
	Payload      RequestPayload
}

// Claim must be called immediately before applying a request. It succeeds once,
// only before the deadline and before a reply or timeout has won.
func (req Request) Claim() bool {
	if req.state == nil {
		return false
	}
	req.state.mu.Lock()
	defer req.state.mu.Unlock()
	if req.state.claimed || req.state.finished || !time.Now().Before(req.state.deadline) {
		return false
	}
	req.state.claimed = true
	return true
}

func (req Request) Reply(success bool) {
	if req.state == nil {
		return
	}
	req.state.mu.Lock()
	defer req.state.mu.Unlock()
	if req.state.finished || !time.Now().Before(req.state.deadline) {
		return
	}
	req.state.finished = true
	req.state.resp <- success
}

type RequestPayload struct {
	MessageId      uint32 `json:"message_id"`
	SentByDeviceId string `json:"sent_by_device_id"`
	Command        struct {
		Endpoint         string                    `json:"endpoint"`
		SessionId        string                    `json:"session_id"`
		Data             []byte                    `json:"data"`
		Value            any                       `json:"value"`
		Position         int64                     `json:"position"`
		Relative         string                    `json:"relative"`
		Context          *connectpb.Context        `json:"context"`
		PlayOrigin       *connectpb.PlayOrigin     `json:"play_origin"`
		Track            *connectpb.ContextTrack   `json:"track"`
		PrevTracks       []*connectpb.ContextTrack `json:"prev_tracks"`
		NextTracks       []*connectpb.ContextTrack `json:"next_tracks"`
		RepeatingTrack   *bool                     `json:"repeating_track"`
		RepeatingContext *bool                     `json:"repeating_context"`
		ShufflingContext *bool                     `json:"shuffling_context"`
		Modes            map[string]string         `json:"modes"`
		LoggingParams    struct {
			CommandInitiatedTime int64    `json:"command_initiated_time"`
			PageInstanceIds      []string `json:"page_instance_ids"`
			InteractionIds       []string `json:"interaction_ids"`
			DeviceIdentifier     string   `json:"device_identifier"`
		} `json:"logging_params"`
		Options struct {
			RestorePaused       string `json:"restore_paused"`
			RestorePosition     string `json:"restore_position"`
			RestoreTrack        string `json:"restore_track"`
			RetainSession       string `json:"retain_session"`
			AlwaysPlaySomething bool   `json:"always_play_something"`
			AllowSeeking        bool   `json:"allow_seeking"`
			SkipTo              struct {
				TrackUid   string `json:"track_uid"`
				TrackUri   string `json:"track_uri"`
				TrackIndex int    `json:"track_index"`
			} `json:"skip_to"`
			InitiallyPaused       bool                                    `json:"initially_paused"`
			SystemInitiated       bool                                    `json:"system_initiated"`
			PlayerOptionsOverride *connectpb.ContextPlayerOptionOverrides `json:"player_options_override"`
			Suppressions          *connectpb.Suppressions                 `json:"suppressions"`
			PrefetchLevel         string                                  `json:"prefetch_level"`
			AudioStream           string                                  `json:"audio_stream"`
			SessionId             string                                  `json:"session_id"`
			License               string                                  `json:"license"`
		} `json:"options"`
		PlayOptions struct {
			OverrideRestrictions bool   `json:"override_restrictions"`
			OnlyForLocalDevice   bool   `json:"only_for_local_device"`
			SystemInitiated      bool   `json:"system_initiated"`
			Reason               string `json:"reason"`
			Operation            string `json:"operation"`
			Trigger              string `json:"trigger"`
		} `json:"play_options"`
		FromDeviceIdentifier string `json:"from_device_identifier"`
	} `json:"command"`
}

func handleTransferEncoding(headers map[string]string, data []byte) ([]byte, error) {
	if transEnc, ok := headers["Transfer-Encoding"]; ok {
		switch transEnc {
		case "gzip":
			gz, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				return nil, fmt.Errorf("invalid gzip stream: %w", err)
			}

			defer func() { _ = gz.Close() }()

			data, err = io.ReadAll(gz)
			if err != nil {
				return nil, fmt.Errorf("failed decompressing gzip payload: %w", err)
			}
		default:
			return nil, fmt.Errorf("unsupported transfer encoding: %s", transEnc)
		}

		delete(headers, "Transfer-Encoding")
	}

	return data, nil
}

func (d *Dealer) handleMessage(rawMsg *RawMessage) {
	//goland:noinspection GoImportUsedAsName
	log := d.log.WithField("uri", rawMsg.Uri)

	if len(rawMsg.Payloads) > 1 {
		log.Warnf("unsupported number of payloads: %d", len(rawMsg.Payloads))
		return
	}

	var matchedReceivers []messageReceiver

	// lookup receivers that want to match this message
	d.messageReceiversLock.RLock()
	for _, recv := range d.messageReceivers {
		for _, uriPrefix := range recv.uriPrefixes {
			if strings.HasPrefix(rawMsg.Uri, uriPrefix) {
				matchedReceivers = append(matchedReceivers, recv)
				break
			}
		}
	}
	d.messageReceiversLock.RUnlock()

	if len(matchedReceivers) == 0 {
		log.Debug("skipping dealer message")
		return
	}

	var payloadBytes []byte
	if len(rawMsg.Payloads) > 0 {
		var err error
		switch payload := rawMsg.Payloads[0].(type) {
		case string:
			payloadBytes, err = base64.StdEncoding.DecodeString(payload)
			if err != nil {
				log.WithError(err).Error("invalid base64 payload")
				return
			}
		case []byte:
			payloadBytes = payload
		default:
			log.Warnf("unsupported payload format: %s", reflect.TypeOf(rawMsg.Payloads[0]))
			return
		}

		payloadBytes, err = handleTransferEncoding(rawMsg.Headers, payloadBytes)
		if err != nil {
			log.WithError(err).Errorf("failed decoding message transfer encoding")
			return
		}
	}

	msg := Message{
		Uri:     rawMsg.Uri,
		Headers: rawMsg.Headers,
		Payload: payloadBytes,
	}

	for _, recv := range matchedReceivers {
		select {
		case recv.c <- msg:
		case <-d.done:
			return
		}
	}
}

func (d *Dealer) ReceiveMessage(uriPrefixes ...string) <-chan Message {
	if len(uriPrefixes) == 0 {
		panic("uri prefixes list cannot be empty")
	}

	d.connMu.RLock()
	select {
	case <-d.done:
		d.connMu.RUnlock()
		c := make(chan Message)
		close(c)
		return c
	default:
	}

	d.messageReceiversLock.Lock()
	c := make(chan Message, dealerMessageChanSize)
	d.messageReceivers = append(d.messageReceivers, messageReceiver{uriPrefixes, c})

	// start receiving if necessary
	d.startReceiving()
	d.messageReceiversLock.Unlock()
	d.connMu.RUnlock()

	return c
}

func (d *Dealer) handleRequest(rawMsg *RawMessage) {
	deadline := time.Now().Add(dealerReplyTimeout)
	//goland:noinspection GoImportUsedAsName
	log := d.log.WithField("uri", rawMsg.MessageIdent)

	d.requestReceiversLock.RLock()
	recv, ok := d.requestReceivers[rawMsg.MessageIdent]
	d.requestReceiversLock.RUnlock()

	if !ok {
		log.Warn("ignoring dealer request")
		return
	}

	payloadBytes, err := handleTransferEncoding(rawMsg.Headers, rawMsg.Payload.Compressed)
	if err != nil {
		log.WithError(err).Errorf("failed decoding request transfer encoding")
		return
	}

	var payload RequestPayload
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		log.WithError(err).Error("failed unmarshalling dealer request payload")
		return
	}

	state := &requestState{deadline: deadline, resp: make(chan bool, 1)}
	select {
	case d.requestSlots <- struct{}{}:
	default:
		if err := d.sendReply(rawMsg.Key, false); err != nil {
			log.WithError(err).Warn("failed sending overload reply")
		}
		return
	}
	d.requestWG.Add(1)
	go func() {
		defer d.requestWG.Done()
		defer func() { <-d.requestSlots }()
		defer func() { state.mu.Lock(); state.finished = true; state.mu.Unlock() }()
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		request := Request{state: state, MessageIdent: rawMsg.MessageIdent, Payload: payload}
		select {
		case recv.c <- request:
		case <-timer.C:
			state.mu.Lock()
			state.finished = true
			state.mu.Unlock()
			if err := d.sendReply(rawMsg.Key, false); err != nil {
				log.WithError(err).Warn("failed sending timeout reply")
			}
			return
		case <-d.done:
			return
		}
		select {
		case success := <-state.resp:
			if err := d.sendReply(rawMsg.Key, success); err != nil {
				log.WithError(err).Warn("failed sending dealer reply")
			}
		case <-timer.C:
			state.mu.Lock()
			if state.finished {
				state.mu.Unlock()
				success := <-state.resp
				if err := d.sendReply(rawMsg.Key, success); err != nil {
					log.WithError(err).Warn("failed sending dealer reply")
				}
				return
			}
			state.finished = true
			state.mu.Unlock()
			if err := d.sendReply(rawMsg.Key, false); err != nil {
				log.WithError(err).Warn("failed sending timeout reply")
			}
		case <-d.done:
		}
	}()

}

// A duplicate registration is a programming error, but the library must not
// crash the host process: it returns a pre-closed channel instead.
func (d *Dealer) ReceiveRequest(uri string) <-chan Request {
	d.connMu.RLock()
	select {
	case <-d.done:
		d.connMu.RUnlock()
		c := make(chan Request)
		close(c)
		return c
	default:
	}

	d.requestReceiversLock.Lock()
	defer d.requestReceiversLock.Unlock()
	defer d.connMu.RUnlock()

	if _, ok := d.requestReceivers[uri]; ok {
		d.log.Errorf("duplicate request receiver for %s", uri)
		c := make(chan Request)
		close(c)
		return c
	}

	// create new receiver
	c := make(chan Request)
	d.requestReceivers[uri] = requestReceiver{c}

	// start receiving if necessary
	d.startReceiving()

	return c
}
