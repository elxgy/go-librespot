//go:build test_unit

package ap_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/devgianlu/shannon"
	librespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/ap"
	"github.com/elxgy/go-librespot/audio"
	"github.com/elxgy/go-librespot/dh"
	"github.com/elxgy/go-librespot/mercury"
	pb "github.com/elxgy/go-librespot/proto/spotify"
	"google.golang.org/protobuf/proto"
)

type teeConn struct {
	net.Conn
	buf bytes.Buffer
}

func (c *teeConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		_, _ = c.buf.Write(b[:n])
	}
	return n, err
}

func (c *teeConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if n > 0 {
		_, _ = c.buf.Write(b[:n])
	}
	return n, err
}

type fakeAPConn struct {
	conn       net.Conn
	sendMu     sync.Mutex
	recvMu     sync.Mutex
	sendCipher *shannon.Shannon
	recvCipher *shannon.Shannon
	sendNonce  uint32
	recvNonce  uint32
	creds      *pb.LoginCredentials
}

func (c *fakeAPConn) sendPacket(pktType ap.PacketType, payload []byte) error {
	pkt := make([]byte, 3+len(payload))
	pkt[0] = byte(pktType)
	binary.BigEndian.PutUint16(pkt[1:3], uint16(len(payload)))
	copy(pkt[3:], payload)

	c.sendMu.Lock()
	defer c.sendMu.Unlock()

	c.sendCipher.NonceU32(c.sendNonce)
	c.sendNonce++
	c.sendCipher.Encrypt(pkt)
	mac := make([]byte, 4)
	c.sendCipher.Finish(mac)

	if _, err := c.conn.Write(pkt); err != nil {
		return err
	}
	_, err := c.conn.Write(mac)
	return err
}

func (c *fakeAPConn) recvPacket() (ap.PacketType, []byte, error) {
	c.recvMu.Lock()
	defer c.recvMu.Unlock()

	c.recvCipher.NonceU32(c.recvNonce)
	c.recvNonce++

	hdr := make([]byte, 3)
	if _, err := io.ReadFull(c.conn, hdr); err != nil {
		return 0, nil, err
	}
	c.recvCipher.Decrypt(hdr)

	payloadLen := binary.BigEndian.Uint16(hdr[1:3])
	payload := make([]byte, payloadLen)
	if _, err := io.ReadFull(c.conn, payload); err != nil {
		return 0, nil, err
	}
	c.recvCipher.Decrypt(payload)

	mac := make([]byte, 4)
	if _, err := io.ReadFull(c.conn, mac); err != nil {
		return 0, nil, err
	}
	if err := c.recvCipher.CheckMac(mac); err != nil {
		return 0, nil, fmt.Errorf("invalid mac: %w", err)
	}
	return ap.PacketType(hdr[0]), payload, nil
}

func (c *fakeAPConn) Close() error { return c.conn.Close() }

func acceptFakeAPHandshake(ln net.Listener, key *rsa.PrivateKey) (*fakeAPConn, error) {
	raw, err := ln.Accept()
	if err != nil {
		return nil, err
	}
	tc := &teeConn{Conn: raw}

	var helloPrefix [2]byte
	if _, err := io.ReadFull(tc, helloPrefix[:]); err != nil {
		_ = raw.Close()
		return nil, err
	}
	var totalLen uint32
	if err := binary.Read(tc, binary.BigEndian, &totalLen); err != nil {
		_ = raw.Close()
		return nil, err
	}
	helloBytes := make([]byte, totalLen-6)
	if _, err := io.ReadFull(tc, helloBytes); err != nil {
		_ = raw.Close()
		return nil, err
	}
	var clientHello pb.ClientHello
	if err := proto.Unmarshal(helloBytes, &clientHello); err != nil {
		_ = raw.Close()
		return nil, err
	}

	serverDH, err := dh.NewDiffieHellman()
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	gs := serverDH.PublicKeyBytes()
	digest := sha1.Sum(gs)
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA1, digest[:])
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	respMsg := &pb.APResponseMessage{
		Challenge: &pb.APChallenge{
			LoginCryptoChallenge: &pb.LoginCryptoChallengeUnion{
				DiffieHellman: &pb.LoginCryptoDiffieHellmanChallenge{
					Gs:                 gs,
					ServerSignatureKey: proto.Int32(0),
					GsSignature:        sig,
				},
			},
			FingerprintChallenge: &pb.FingerprintChallengeUnion{},
			PowChallenge:         &pb.PoWChallengeUnion{},
			CryptoChallenge:      &pb.CryptoChallengeUnion{},
			ServerNonce:          bytes.Repeat([]byte{0x42}, 16),
		},
	}
	respBytes, err := proto.Marshal(respMsg)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	if err := binary.Write(tc, binary.BigEndian, uint32(4+len(respBytes))); err != nil {
		_ = raw.Close()
		return nil, err
	}
	if _, err := tc.Write(respBytes); err != nil {
		_ = raw.Close()
		return nil, err
	}

	exchangeData := append([]byte(nil), tc.buf.Bytes()...)
	sharedSecret := serverDH.Exchange(clientHello.GetLoginCryptoHello().GetDiffieHellman().GetGc())

	macData := make([]byte, 0, sha1.Size*5)
	mac := hmac.New(sha1.New, sharedSecret)
	for i := byte(1); i < 6; i++ {
		mac.Reset()
		mac.Write(exchangeData)
		mac.Write([]byte{i})
		macData = mac.Sum(macData)
	}
	expectedHmac := hmac.New(sha1.New, macData[:20])
	expectedHmac.Write(exchangeData)

	var plainLen uint32
	if err := binary.Read(raw, binary.BigEndian, &plainLen); err != nil {
		_ = raw.Close()
		return nil, err
	}
	plainBytes := make([]byte, plainLen-4)
	if _, err := io.ReadFull(raw, plainBytes); err != nil {
		_ = raw.Close()
		return nil, err
	}
	var clientPlain pb.ClientResponsePlaintext
	if err := proto.Unmarshal(plainBytes, &clientPlain); err != nil {
		_ = raw.Close()
		return nil, err
	}
	if !hmac.Equal(clientPlain.GetLoginCryptoResponse().GetDiffieHellman().GetHmac(), expectedHmac.Sum(nil)) {
		_ = raw.Close()
		return nil, errors.New("hmac mismatch")
	}

	fc := &fakeAPConn{
		conn:       raw,
		sendCipher: shannon.New(macData[52:84]),
		recvCipher: shannon.New(macData[20:52]),
	}

	pktType, loginPayload, err := fc.recvPacket()
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	if pktType != ap.PacketTypeLogin {
		_ = raw.Close()
		return nil, fmt.Errorf("unexpected login packet %v", pktType)
	}
	var loginReq pb.ClientResponseEncrypted
	if err := proto.Unmarshal(loginPayload, &loginReq); err != nil {
		_ = raw.Close()
		return nil, err
	}
	fc.creds = loginReq.GetLoginCredentials()

	welcomePayload, err := proto.Marshal(&pb.APWelcome{
		CanonicalUsername:           proto.String("testuser"),
		AccountTypeLoggedIn:         pb.AccountType_Spotify.Enum(),
		CredentialsTypeLoggedIn:     pb.AccountType_Spotify.Enum(),
		ReusableAuthCredentialsType: pb.AuthenticationType_AUTHENTICATION_STORED_SPOTIFY_CREDENTIALS.Enum(),
		ReusableAuthCredentials:     []byte("reusable-credentials"),
	})
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	if err := fc.sendPacket(ap.PacketTypeAPWelcome, welcomePayload); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return fc, nil
}

func parseRequestKeySeq(payload []byte) (uint32, error) {
	if len(payload) < 40 {
		return 0, fmt.Errorf("short request key payload: %d", len(payload))
	}
	// fileId (20) + gid (16) + seq (4) + zero (2)
	return binary.BigEndian.Uint32(payload[36:40]), nil
}

func buildKeyResponse(seq uint32, key []byte) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, seq)
	buf.Write(key)
	return buf.Bytes()
}

func parseMercuryReqSeq(payload []byte) (uint64, error) {
	r := bytes.NewReader(payload)
	var seqLen uint16
	if err := binary.Read(r, binary.BigEndian, &seqLen); err != nil {
		return 0, err
	}
	if seqLen != 8 {
		return 0, fmt.Errorf("unexpected seq len %d", seqLen)
	}
	var seq uint64
	if err := binary.Read(r, binary.BigEndian, &seq); err != nil {
		return 0, err
	}
	return seq, nil
}

func buildMercuryResponse(seq uint64, status int32, body []byte) []byte {
	hdrBytes, _ := proto.Marshal(&pb.MercuryHeader{StatusCode: proto.Int32(status)})
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, uint16(8))
	_ = binary.Write(&buf, binary.BigEndian, seq)
	_ = binary.Write(&buf, binary.BigEndian, uint8(1))
	_ = binary.Write(&buf, binary.BigEndian, uint16(2))
	_ = binary.Write(&buf, binary.BigEndian, uint16(len(hdrBytes)))
	buf.Write(hdrBytes)
	_ = binary.Write(&buf, binary.BigEndian, uint16(len(body)))
	buf.Write(body)
	return buf.Bytes()
}

func TestTwoGenerationAPReplacementAndLatePackets(t *testing.T) {
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ap.SetServerSigPubKeyForTest(&privKey.PublicKey))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	accepted := make(chan *fakeAPConn, 4)
	acceptErr := make(chan error, 4)
	go func() {
		for {
			fc, err := acceptFakeAPHandshake(ln, privKey)
			if err != nil {
				acceptErr <- err
				return
			}
			accepted <- fc
		}
	}()

	log := &librespot.NullLogger{}
	apClient := ap.NewAccesspoint(log, func(context.Context) string {
		return ln.Addr().String()
	}, "test-device", context.Background())
	t.Cleanup(apClient.Close)

	connectCtx, connectCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer connectCancel()
	if err := apClient.ConnectSpotifyToken(connectCtx, "testuser", "initial-token"); err != nil {
		select {
		case aerr := <-acceptErr:
			t.Fatalf("connect gen1: %v (server accept err: %v)", err, aerr)
		default:
			t.Fatalf("connect gen1: %v", err)
		}
	}

	var gen1Conn *fakeAPConn
	select {
	case gen1Conn = <-accepted:
	case err := <-acceptErr:
		t.Fatalf("accept gen1: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for gen1 server conn")
	}
	defer func() { _ = gen1Conn.Close() }()

	keyProv := audio.NewAudioKeyProvider(log, apClient, context.Background())
	mercClient := mercury.NewClient(log, apClient, context.Background())

	fileID := bytes.Repeat([]byte{0x11}, 20)
	gid := bytes.Repeat([]byte{0x22}, 16)

	// Gen 1: healthy audio-key, Mercury, and ping/pong traffic.
	gen1Key := bytes.Repeat([]byte{0xaa}, 16)
	keyRes1 := make(chan []byte, 1)
	keyErr1 := make(chan error, 1)
	go func() {
		k, err := keyProv.Request(context.Background(), gid, fileID)
		if err != nil {
			keyErr1 <- err
			return
		}
		keyRes1 <- k
	}()
	pktType, payload, err := gen1Conn.recvPacket()
	if err != nil || pktType != ap.PacketTypeRequestKey {
		t.Fatalf("gen1 key recv: type=%v err=%v", pktType, err)
	}
	seq1, err := parseRequestKeySeq(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := gen1Conn.sendPacket(ap.PacketTypeAesKey, buildKeyResponse(seq1, gen1Key)); err != nil {
		t.Fatal(err)
	}
	select {
	case k := <-keyRes1:
		if !bytes.Equal(k, gen1Key) {
			t.Fatalf("gen1 key mismatch: %x", k)
		}
	case err := <-keyErr1:
		t.Fatalf("gen1 key error: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("gen1 key timed out")
	}

	mercRes1 := make(chan []byte, 1)
	mercErr1 := make(chan error, 1)
	go func() {
		b, err := mercClient.Request(context.Background(), "GET", "hm://gen1", nil, []byte("hello"))
		if err != nil {
			mercErr1 <- err
			return
		}
		mercRes1 <- b
	}()
	pktType, payload, err = gen1Conn.recvPacket()
	if err != nil || pktType != ap.PacketTypeMercuryReq {
		t.Fatalf("gen1 mercury recv: type=%v err=%v", pktType, err)
	}
	mseq1, err := parseMercuryReqSeq(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := gen1Conn.sendPacket(ap.PacketTypeMercuryReq, buildMercuryResponse(mseq1, 200, []byte("gen1-ok"))); err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-mercRes1:
		if string(body) != "gen1-ok" {
			t.Fatalf("gen1 mercury body %q", body)
		}
	case err := <-mercErr1:
		t.Fatalf("gen1 mercury error: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("gen1 mercury timed out")
	}

	if err := gen1Conn.sendPacket(ap.PacketTypePing, []byte("ping-gen1")); err != nil {
		t.Fatal(err)
	}
	pktType, payload, err = gen1Conn.recvPacket()
	if err != nil || pktType != ap.PacketTypePong || string(payload) != "ping-gen1" {
		t.Fatalf("gen1 pong: type=%v payload=%q err=%v", pktType, payload, err)
	}
	if err := gen1Conn.sendPacket(ap.PacketTypePongAck, nil); err != nil {
		t.Fatal(err)
	}

	// Gen 1: cancelled request followed by late response packet from Gen 1.
	cancelCtx, cancelReq := context.WithCancel(context.Background())
	cancelledErr := make(chan error, 1)
	go func() {
		_, err := keyProv.Request(cancelCtx, gid, fileID)
		cancelledErr <- err
	}()
	pktType, payload, err = gen1Conn.recvPacket()
	if err != nil || pktType != ap.PacketTypeRequestKey {
		t.Fatalf("gen1 cancelled key recv: type=%v err=%v", pktType, err)
	}
	cancelledSeq, err := parseRequestKeySeq(payload)
	if err != nil {
		t.Fatal(err)
	}
	cancelReq()
	select {
	case err := <-cancelledErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled key request did not exit")
	}
	// Send late response for the already-cancelled request; must be ignored cleanly.
	if err := gen1Conn.sendPacket(ap.PacketTypeAesKey, buildKeyResponse(cancelledSeq, bytes.Repeat([]byte{0xee}, 16))); err != nil {
		t.Fatal(err)
	}

	// Gen 1: enqueue pending key + Mercury requests, then force real AP replacement.
	gen1Done := apClient.GenerationDone()
	pendingKeyErr := make(chan error, 1)
	pendingMercErr := make(chan error, 1)
	go func() {
		_, err := keyProv.Request(context.Background(), gid, fileID)
		pendingKeyErr <- err
	}()
	go func() {
		_, err := mercClient.Request(context.Background(), "GET", "hm://gen1-pending", nil, nil)
		pendingMercErr <- err
	}()

	var oldKeySeq uint32
	var oldMercSeq uint64
	gotKey, gotMerc := false, false
	for !gotKey || !gotMerc {
		pt, pl, err := gen1Conn.recvPacket()
		if err != nil {
			t.Fatalf("gen1 pending recv: %v", err)
		}
		switch pt {
		case ap.PacketTypeRequestKey:
			oldKeySeq, err = parseRequestKeySeq(pl)
			if err != nil {
				t.Fatal(err)
			}
			gotKey = true
		case ap.PacketTypeMercuryReq:
			oldMercSeq, err = parseMercuryReqSeq(pl)
			if err != nil {
				t.Fatal(err)
			}
			gotMerc = true
		}
	}

	// Drop Gen 1 connection to trigger automatic reconnect to Gen 2.
	_ = gen1Conn.Close()

	select {
	case err := <-pendingKeyErr:
		if !errors.Is(err, ap.ErrAccesspointReconnected) {
			t.Fatalf("pending key got %v, want ErrAccesspointReconnected", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending key did not fail on replacement")
	}
	select {
	case err := <-pendingMercErr:
		if !errors.Is(err, ap.ErrAccesspointReconnected) {
			t.Fatalf("pending mercury got %v, want ErrAccesspointReconnected", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending mercury did not fail on replacement")
	}

	var gen2Conn *fakeAPConn
	select {
	case gen2Conn = <-accepted:
	case err := <-acceptErr:
		t.Fatalf("accept gen2: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for gen2 reconnect")
	}
	defer func() { _ = gen2Conn.Close() }()

	if gen2Conn.creds.GetTyp() != pb.AuthenticationType_AUTHENTICATION_STORED_SPOTIFY_CREDENTIALS {
		t.Fatalf("gen2 expected stored creds, got %v", gen2Conn.creds.GetTyp())
	}

	// Wait for renewed generation channel to become active.
	deadline := time.Now().Add(3 * time.Second)
	for {
		gen2 := apClient.GenerationDone()
		select {
		case <-gen2:
			if time.Now().After(deadline) {
				t.Fatal("gen2 generation never renewed")
			}
			time.Sleep(5 * time.Millisecond)
		default:
			if gen2 == gen1Done {
				t.Fatal("generation channel was not replaced")
			}
			goto gen2Ready
		}
	}

gen2Ready:
	// Old-generation SendForGeneration must be rejected and never written to Gen 2.
	if err := apClient.SendForGeneration(context.Background(), gen1Done, ap.PacketTypePing, []byte("stale")); !errors.Is(err, ap.ErrAccesspointReconnected) {
		t.Fatalf("stale SendForGeneration got %v, want ErrAccesspointReconnected", err)
	}

	// Deliver stale/late packets bearing Gen 1 sequences; they must be ignored cleanly.
	if err := gen2Conn.sendPacket(ap.PacketTypeAesKey, buildKeyResponse(oldKeySeq, bytes.Repeat([]byte{0xde}, 16))); err != nil {
		t.Fatal(err)
	}
	if err := gen2Conn.sendPacket(ap.PacketTypeMercuryReq, buildMercuryResponse(oldMercSeq, 200, []byte("stale-merc"))); err != nil {
		t.Fatal(err)
	}

	// Gen 2: verify healthy ping/pong, audio-key, and Mercury traffic.
	if err := gen2Conn.sendPacket(ap.PacketTypePing, []byte("ping-gen2")); err != nil {
		t.Fatal(err)
	}
	pktType, payload, err = gen2Conn.recvPacket()
	if err != nil || pktType != ap.PacketTypePong || string(payload) != "ping-gen2" {
		t.Fatalf("gen2 pong: type=%v payload=%q err=%v", pktType, payload, err)
	}
	if err := gen2Conn.sendPacket(ap.PacketTypePongAck, nil); err != nil {
		t.Fatal(err)
	}

	gen2Key := bytes.Repeat([]byte{0xbb}, 16)
	keyRes2 := make(chan []byte, 1)
	keyErr2 := make(chan error, 1)
	go func() {
		k, err := keyProv.Request(context.Background(), gid, fileID)
		if err != nil {
			keyErr2 <- err
			return
		}
		keyRes2 <- k
	}()
	pktType, payload, err = gen2Conn.recvPacket()
	if err != nil || pktType != ap.PacketTypeRequestKey {
		t.Fatalf("gen2 key recv: type=%v err=%v", pktType, err)
	}
	seq2, err := parseRequestKeySeq(payload)
	if err != nil {
		t.Fatal(err)
	}
	if seq2 == oldKeySeq {
		t.Fatalf("gen2 reused old key seq %d", seq2)
	}
	if err := gen2Conn.sendPacket(ap.PacketTypeAesKey, buildKeyResponse(seq2, gen2Key)); err != nil {
		t.Fatal(err)
	}
	select {
	case k := <-keyRes2:
		if !bytes.Equal(k, gen2Key) {
			t.Fatalf("gen2 key mismatch: %x", k)
		}
	case err := <-keyErr2:
		t.Fatalf("gen2 key error: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("gen2 key timed out")
	}

	mercRes2 := make(chan []byte, 1)
	mercErr2 := make(chan error, 1)
	go func() {
		b, err := mercClient.Request(context.Background(), "GET", "hm://gen2", nil, []byte("hello2"))
		if err != nil {
			mercErr2 <- err
			return
		}
		mercRes2 <- b
	}()
	pktType, payload, err = gen2Conn.recvPacket()
	if err != nil || pktType != ap.PacketTypeMercuryReq {
		t.Fatalf("gen2 mercury recv: type=%v err=%v", pktType, err)
	}
	mseq2, err := parseMercuryReqSeq(payload)
	if err != nil {
		t.Fatal(err)
	}
	if mseq2 == oldMercSeq {
		t.Fatalf("gen2 reused old mercury seq %d", mseq2)
	}
	if err := gen2Conn.sendPacket(ap.PacketTypeMercuryReq, buildMercuryResponse(mseq2, 200, []byte("gen2-ok"))); err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-mercRes2:
		if string(body) != "gen2-ok" {
			t.Fatalf("gen2 mercury body %q", body)
		}
	case err := <-mercErr2:
		t.Fatalf("gen2 mercury error: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("gen2 mercury timed out")
	}
}
