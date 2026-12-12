import assert from 'node:assert/strict';
import { randomBytes } from 'node:crypto';
import { describe, it } from 'node:test';
import {
  GIAN_IM_AUTH_HEADERS,
  GIAN_IM_EMPTY_BODY_SHA256,
  buildCanonicalSigningString,
  generateEd25519KeyPair,
  generateNonce,
  importEd25519PrivateKey,
  importEd25519PublicKey,
  sha256Hex,
  signGianImRequest,
  verifyGianImSignature,
} from '../src/index.js';

describe('crypto & gian-im-v1 canonical Ed25519 signing', () => {
  it('generates valid Ed25519 keypairs with 43-char Base64url raw 32-byte public keys', () => {
    const kp = generateEd25519KeyPair();
    assert.equal(kp.publicKey.length, 43);
    assert.match(kp.publicKey, /^[A-Za-z0-9_-]{43}$/);
    assert.equal(Buffer.from(kp.publicKey, 'base64url').length, 32);

    // Public and private keys import cleanly into Node KeyObjects
    const pubObj = importEd25519PublicKey(kp.publicKey);
    const privObj = importEd25519PrivateKey(kp.privateKey);
    assert.equal(pubObj.asymmetricKeyType, 'ed25519');
    assert.equal(privObj.asymmetricKeyType, 'ed25519');
  });

  it('supports importing raw 32-byte Ed25519 private seed as well as PKCS#8 DER', () => {
    const seed = randomBytes(32).toString('base64url');
    const privObj = importEd25519PrivateKey(seed);
    assert.equal(privObj.asymmetricKeyType, 'ed25519');
  });

  it('constructs exact 6-line canonical signing string without trailing newline', () => {
    const canonical = buildCanonicalSigningString({
      method: 'get',
      requestPathAndQuery: '/v1/ws?after_seq=42',
      timestamp: '1797065678',
      nonce: 'k8V3mN9pQ2rS5tU7vW0xYz',
      bodySha256Hex: sha256Hex(null),
    });

    assert.equal(
      canonical,
      [
        'gian-im-v1',
        'GET',
        '/v1/ws?after_seq=42',
        '1797065678',
        'k8V3mN9pQ2rS5tU7vW0xYz',
        GIAN_IM_EMPTY_BODY_SHA256,
      ].join('\n'),
    );
    assert.equal(canonical.endsWith('\n'), false);
  });

  it('generates valid nonces and signs/verifies requests with and without JSON bodies', () => {
    const kp = generateEd25519KeyPair();
    const nonce = generateNonce();
    assert.match(nonce, /^[A-Za-z0-9._~-]{16,64}$/);

    const body = JSON.stringify({ client_msg_id: 'msg-1', body: 'Hello Gian-IM!' });
    const headers = signGianImRequest({
      method: 'POST',
      requestPathAndQuery: '/v1/conversations/conv_01/messages',
      deviceId: 'dev_01TEST',
      privateKey: kp.privateKey,
      body,
      timestampSeconds: 1797065678,
      nonce,
    });

    assert.equal(headers[GIAN_IM_AUTH_HEADERS.DEVICE_ID], 'dev_01TEST');
    assert.equal(headers[GIAN_IM_AUTH_HEADERS.TIMESTAMP], '1797065678');
    assert.equal(headers[GIAN_IM_AUTH_HEADERS.NONCE], nonce);
    assert.equal(headers[GIAN_IM_AUTH_HEADERS.SIGNATURE].length, 86);

    const valid = verifyGianImSignature({
      method: 'POST',
      requestPathAndQuery: '/v1/conversations/conv_01/messages',
      timestamp: headers[GIAN_IM_AUTH_HEADERS.TIMESTAMP],
      nonce: headers[GIAN_IM_AUTH_HEADERS.NONCE],
      body,
      publicKey: kp.publicKey,
      signature: headers[GIAN_IM_AUTH_HEADERS.SIGNATURE],
    });
    assert.equal(valid, true);

    // Tampered body must fail verification
    const tamperedBody = verifyGianImSignature({
      method: 'POST',
      requestPathAndQuery: '/v1/conversations/conv_01/messages',
      timestamp: headers[GIAN_IM_AUTH_HEADERS.TIMESTAMP],
      nonce: headers[GIAN_IM_AUTH_HEADERS.NONCE],
      body: JSON.stringify({ client_msg_id: 'msg-1', body: 'Tampered!' }),
      publicKey: kp.publicKey,
      signature: headers[GIAN_IM_AUTH_HEADERS.SIGNATURE],
    });
    assert.equal(tamperedBody, false);

    // Tampered query path must fail verification
    const tamperedPath = verifyGianImSignature({
      method: 'POST',
      requestPathAndQuery: '/v1/conversations/conv_02/messages',
      timestamp: headers[GIAN_IM_AUTH_HEADERS.TIMESTAMP],
      nonce: headers[GIAN_IM_AUTH_HEADERS.NONCE],
      body,
      publicKey: kp.publicKey,
      signature: headers[GIAN_IM_AUTH_HEADERS.SIGNATURE],
    });
    assert.equal(tamperedPath, false);
  });
});
