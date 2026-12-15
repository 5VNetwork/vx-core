package util

import (
	"bytes"
	"crypto/ecdh"
	"testing"

	"github.com/xtls/reality"
	"github.com/xtls/reality/hpke"
	"golang.org/x/crypto/cryptobyte"
)

// parsedECHConfig is an ECHConfig (draft-ietf-tls-esni) read back from its wire form.
type parsedECHConfig struct {
	version       uint16
	configID      uint8
	kemID         uint16
	publicKey     []byte
	cipherSuites  []reality.EchCipher
	maxNameLength uint8
	publicName    []byte
	extensions    []byte
}

func parseECHConfig(t *testing.T, data []byte) parsedECHConfig {
	t.Helper()
	var c parsedECHConfig
	s := cryptobyte.String(data)
	var contents cryptobyte.String
	if !s.ReadUint16(&c.version) || !s.ReadUint16LengthPrefixed(&contents) || !s.Empty() {
		t.Fatalf("malformed ECHConfig header: %x", data)
	}
	var publicKey, suites, publicName, extensions cryptobyte.String
	if !contents.ReadUint8(&c.configID) ||
		!contents.ReadUint16(&c.kemID) ||
		!contents.ReadUint16LengthPrefixed(&publicKey) ||
		!contents.ReadUint16LengthPrefixed(&suites) ||
		!contents.ReadUint8(&c.maxNameLength) ||
		!contents.ReadUint8LengthPrefixed(&publicName) ||
		!contents.ReadUint16LengthPrefixed(&extensions) ||
		!contents.Empty() {
		t.Fatalf("malformed ECHConfig contents: %x", data)
	}
	for !suites.Empty() {
		var suite reality.EchCipher
		if !suites.ReadUint16(&suite.KDFID) || !suites.ReadUint16(&suite.AEADID) {
			t.Fatalf("malformed cipher suites: %x", data)
		}
		c.cipherSuites = append(c.cipherSuites, suite)
	}
	c.publicKey = publicKey
	c.publicName = publicName
	c.extensions = extensions
	return c
}

func TestGenerateECHKeySet(t *testing.T) {
	config, priv, err := GenerateECHKeySet(7, "public.example.com", hpke.DHKEM_X25519_HKDF_SHA256)
	if err != nil {
		t.Fatalf("GenerateECHKeySet returned error: %v", err)
	}
	if config.Version != ExtensionEncryptedClientHello {
		t.Errorf("version = %#x, want %#x", config.Version, ExtensionEncryptedClientHello)
	}
	if config.ConfigID != 7 {
		t.Errorf("config id = %d, want 7", config.ConfigID)
	}
	if string(config.PublicName) != "public.example.com" {
		t.Errorf("public name = %q", config.PublicName)
	}
	if config.KemID != hpke.DHKEM_X25519_HKDF_SHA256 {
		t.Errorf("kem = %#x", config.KemID)
	}
	if len(config.SymmetricCipherSuite) != 9 {
		t.Errorf("expected 9 cipher suites, got %d", len(config.SymmetricCipherSuite))
	}
	if len(priv) != 32 {
		t.Fatalf("private key length = %d, want 32", len(priv))
	}

	// the public key in the config must belong to the returned private key
	key, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		t.Fatalf("private key is not a valid X25519 key: %v", err)
	}
	if !bytes.Equal(key.PublicKey().Bytes(), config.PublicKey) {
		t.Fatal("public key in config does not match the private key")
	}
}

func TestGenerateECHKeySetIsRandom(t *testing.T) {
	_, priv1, err := GenerateECHKeySet(0, "a.example.com", hpke.DHKEM_X25519_HKDF_SHA256)
	if err != nil {
		t.Fatal(err)
	}
	_, priv2, err := GenerateECHKeySet(0, "a.example.com", hpke.DHKEM_X25519_HKDF_SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(priv1, priv2) {
		t.Fatal("two generated key sets share a private key")
	}
}

func TestMarshalBinary(t *testing.T) {
	config, _, err := GenerateECHKeySet(3, "outer.example.com", hpke.DHKEM_X25519_HKDF_SHA256)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxNameLength = 64

	data, err := MarshalBinary(config)
	if err != nil {
		t.Fatalf("MarshalBinary returned error: %v", err)
	}
	got := parseECHConfig(t, data)

	if got.version != ExtensionEncryptedClientHello {
		t.Errorf("version = %#x", got.version)
	}
	if got.configID != 3 {
		t.Errorf("config id = %d, want 3", got.configID)
	}
	if got.kemID != hpke.DHKEM_X25519_HKDF_SHA256 {
		t.Errorf("kem = %#x", got.kemID)
	}
	if !bytes.Equal(got.publicKey, config.PublicKey) {
		t.Errorf("public key = %x, want %x", got.publicKey, config.PublicKey)
	}
	if len(got.cipherSuites) != len(config.SymmetricCipherSuite) {
		t.Fatalf("got %d cipher suites, want %d", len(got.cipherSuites), len(config.SymmetricCipherSuite))
	}
	for i, suite := range config.SymmetricCipherSuite {
		if got.cipherSuites[i] != suite {
			t.Errorf("cipher suite %d = %+v, want %+v", i, got.cipherSuites[i], suite)
		}
	}
	if got.maxNameLength != 64 {
		t.Errorf("max name length = %d, want 64", got.maxNameLength)
	}
	if string(got.publicName) != "outer.example.com" {
		t.Errorf("public name = %q", got.publicName)
	}
	if len(got.extensions) != 0 {
		t.Errorf("expected no extensions, got %x", got.extensions)
	}
}

func TestExecuteECH(t *testing.T) {
	configList, keySet, err := ExecuteECH("ech.example.com")
	if err != nil {
		t.Fatalf("ExecuteECH returned error: %v", err)
	}

	// configList is an ECHConfigList: a uint16 length prefixed list of ECHConfig
	s := cryptobyte.String(configList)
	var list cryptobyte.String
	if !s.ReadUint16LengthPrefixed(&list) || !s.Empty() {
		t.Fatalf("config list is not length prefixed: %x", configList)
	}
	config := parseECHConfig(t, list)
	if string(config.publicName) != "ech.example.com" {
		t.Errorf("public name = %q", config.publicName)
	}

	// keySet is: uint16 len | private key | uint16 len | ECHConfig
	k := cryptobyte.String(keySet)
	var priv, keyConfig cryptobyte.String
	if !k.ReadUint16LengthPrefixed(&priv) || !k.ReadUint16LengthPrefixed(&keyConfig) || !k.Empty() {
		t.Fatalf("malformed key set: %x", keySet)
	}
	if !bytes.Equal(keyConfig, list) {
		t.Fatal("config in key set differs from config in config list")
	}
	key, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		t.Fatalf("invalid private key: %v", err)
	}
	if !bytes.Equal(key.PublicKey().Bytes(), config.publicKey) {
		t.Fatal("private key in key set does not match the config's public key")
	}
}

func TestExecuteECHGeneratesNewKeysEachCall(t *testing.T) {
	config1, key1, err := ExecuteECH("ech.example.com")
	if err != nil {
		t.Fatal(err)
	}
	config2, key2, err := ExecuteECH("ech.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(config1, config2) || bytes.Equal(key1, key2) {
		t.Fatal("ExecuteECH returned the same keys twice")
	}
}
