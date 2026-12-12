import {
  createHash,
  createPrivateKey,
  createPublicKey,
  generateKeyPairSync,
  randomBytes,
  sign as cryptoSign,
  verify as cryptoVerify,
  type KeyObject,
} from 'node:crypto';
import {
  GIAN_IM_AUTH_HEADERS,
  GIAN_IM_EMPTY_BODY_SHA256,
  GIAN_IM_SIGNING_DOMAIN,
  GianImError,
  type DeviceId,
  type Ed25519PublicKeyBase64Url,
  type Ed25519SignatureBase64Url,
} from './contract.js';

/** Fixed 12-byte ASN.1 DER SubjectPublicKeyInfo prefix for Ed25519 (RFC 8410). */
const ED25519_SPKI_PREFIX = Buffer.from('302a300506032b6570032100', 'hex');

/** Fixed 16-byte ASN.1 DER PKCS#8 PrivateKeyInfo prefix for raw 32-byte Ed25519 seed (RFC 8410). */
const ED25519_PKCS8_PREFIX = Buffer.from('302e020100300506032b657004220420', 'hex');

export interface GeneratedEd25519KeyPair {
  /** Raw 32-byte Ed25519 public key encoded as 43-char unpadded Base64url. */
  publicKey: Ed25519PublicKeyBase64Url;
  /** PKCS#8 DER private key encoded as unpadded Base64url (never sent over the wire). */
  privateKey: string;
}

/** Generates a fresh Ed25519 device keypair using Node's native crypto module. */
export function generateEd25519KeyPair(): GeneratedEd25519KeyPair {
  const { publicKey, privateKey } = generateKeyPairSync('ed25519');
  const spki = publicKey.export({ format: 'der', type: 'spki' });
  const pkcs8 = privateKey.export({ format: 'der', type: 'pkcs8' });

  if (spki.length !== ED25519_SPKI_PREFIX.length + 32 || !spki.subarray(0, ED25519_SPKI_PREFIX.length).equals(ED25519_SPKI_PREFIX)) {
    throw new GianImError({
      code: 'KEY_STORE_ERROR',
      message: 'Unexpected Ed25519 SPKI DER layout.',
    });
  }

  const rawPub = spki.subarray(ED25519_SPKI_PREFIX.length);
  return {
    publicKey: rawPub.toString('base64url'),
    privateKey: pkcs8.toString('base64url'),
  };
}

/** Imports a Base64url-encoded PKCS#8 DER key or raw 32-byte Ed25519 seed into a KeyObject. */
export function importEd25519PrivateKey(encoded: string): KeyObject {
  let bytes: Buffer;
  try {
    bytes = Buffer.from(encoded, 'base64url');
  } catch (cause) {
    throw new GianImError({
      code: 'KEY_STORE_ERROR',
      message: 'Invalid Base64url encoding for stored Ed25519 private key.',
      cause,
    });
  }

  let pkcs8: Buffer;
  if (bytes.length === 32) {
    pkcs8 = Buffer.concat([ED25519_PKCS8_PREFIX, bytes]);
  } else if (bytes.length === ED25519_PKCS8_PREFIX.length + 32) {
    pkcs8 = bytes;
  } else {
    throw new GianImError({
      code: 'KEY_STORE_ERROR',
      message: `Invalid Ed25519 private key length (${bytes.length} bytes). Expected 32-byte seed or 48-byte PKCS#8 DER.`,
    });
  }

  try {
    return createPrivateKey({ key: pkcs8, format: 'der', type: 'pkcs8' });
  } catch (cause) {
    throw new GianImError({
      code: 'KEY_STORE_ERROR',
      message: 'Failed to parse Ed25519 private key.',
      cause,
    });
  }
}

/** Imports a 43-char unpadded Base64url raw 32-byte Ed25519 public key into a KeyObject. */
export function importEd25519PublicKey(publicKeyBase64Url: Ed25519PublicKeyBase64Url): KeyObject {
  if (publicKeyBase64Url.length !== 43) {
    throw new GianImError({
      code: 'INVALID_ARGUMENT',
      message: 'Ed25519 public key must be a 43-character unpadded Base64url string.',
    });
  }
  const raw = Buffer.from(publicKeyBase64Url, 'base64url');
  if (raw.length !== 32) {
    throw new GianImError({
      code: 'INVALID_ARGUMENT',
      message: 'Ed25519 public key must decode to exactly 32 bytes.',
    });
  }
  const spki = Buffer.concat([ED25519_SPKI_PREFIX, raw]);
  return createPublicKey({ key: spki, format: 'der', type: 'spki' });
}

/** Computes lowercase 64-char hex SHA-256 of raw body bytes (empty body returns canonical constant). */
export function sha256Hex(body?: Uint8Array | Buffer | string | null): string {
  if (body === undefined || body === null) {
    return GIAN_IM_EMPTY_BODY_SHA256;
  }
  const buf = typeof body === 'string' ? Buffer.from(body, 'utf8') : Buffer.from(body);
  if (buf.length === 0) {
    return GIAN_IM_EMPTY_BODY_SHA256;
  }
  return createHash('sha256').update(buf).digest('hex');
}

/** Generates a cryptographically random 22-char Base64url nonce (16 random bytes). */
export function generateNonce(): string {
  return randomBytes(16).toString('base64url');
}

/**
 * Builds the exact 6-line `gian-im-v1` canonical signing string (§4.3 / §4.4).
 * No trailing newline.
 */
export function buildCanonicalSigningString(params: {
  method: string;
  requestPathAndQuery: string;
  timestamp: string;
  nonce: string;
  bodySha256Hex: string;
}): string {
  return [
    GIAN_IM_SIGNING_DOMAIN,
    params.method.toUpperCase(),
    params.requestPathAndQuery,
    params.timestamp,
    params.nonce,
    params.bodySha256Hex,
  ].join('\n');
}

export interface SignedAuthHeaders {
  [GIAN_IM_AUTH_HEADERS.DEVICE_ID]: DeviceId;
  [GIAN_IM_AUTH_HEADERS.TIMESTAMP]: string;
  [GIAN_IM_AUTH_HEADERS.NONCE]: string;
  [GIAN_IM_AUTH_HEADERS.SIGNATURE]: Ed25519SignatureBase64Url;
}

export interface SignRequestInput {
  method: string;
  /** Exact raw request target starting with `/` (e.g. `/v1/ws?after_seq=42` or `/v1/me`). */
  requestPathAndQuery: string;
  deviceId: DeviceId;
  privateKey: string | KeyObject;
  body?: Uint8Array | Buffer | string | null;
  /** Optional Unix epoch seconds override (defaults to current UTC seconds). */
  timestampSeconds?: number;
  /** Optional nonce override (defaults to 16 random bytes as 22-char Base64url). */
  nonce?: string;
}

/** Signs an HTTP request or WebSocket Upgrade and returns the four `X-Gian-*` auth headers. */
export function signGianImRequest(input: SignRequestInput): SignedAuthHeaders {
  const timestamp = String(input.timestampSeconds ?? Math.floor(Date.now() / 1000));
  const nonce = input.nonce ?? generateNonce();
  const bodySha256Hex = sha256Hex(input.body);
  const canonical = buildCanonicalSigningString({
    method: input.method,
    requestPathAndQuery: input.requestPathAndQuery,
    timestamp,
    nonce,
    bodySha256Hex,
  });

  const keyObj =
    typeof input.privateKey === 'string'
      ? importEd25519PrivateKey(input.privateKey)
      : input.privateKey;
  const sig = cryptoSign(null, Buffer.from(canonical, 'utf8'), keyObj);

  return {
    [GIAN_IM_AUTH_HEADERS.DEVICE_ID]: input.deviceId,
    [GIAN_IM_AUTH_HEADERS.TIMESTAMP]: timestamp,
    [GIAN_IM_AUTH_HEADERS.NONCE]: nonce,
    [GIAN_IM_AUTH_HEADERS.SIGNATURE]: sig.toString('base64url'),
  };
}

/** Verifies an Ed25519 signature over a `gian-im-v1` canonical string. */
export function verifyGianImSignature(params: {
  method: string;
  requestPathAndQuery: string;
  timestamp: string;
  nonce: string;
  body?: Uint8Array | Buffer | string | null;
  publicKey: Ed25519PublicKeyBase64Url;
  signature: Ed25519SignatureBase64Url;
}): boolean {
  if (params.signature.length !== 86) {
    return false;
  }
  const sigBytes = Buffer.from(params.signature, 'base64url');
  if (sigBytes.length !== 64) {
    return false;
  }
  const canonical = buildCanonicalSigningString({
    method: params.method,
    requestPathAndQuery: params.requestPathAndQuery,
    timestamp: params.timestamp,
    nonce: params.nonce,
    bodySha256Hex: sha256Hex(params.body),
  });
  const pubKeyObj = importEd25519PublicKey(params.publicKey);
  return cryptoVerify(null, Buffer.from(canonical, 'utf8'), pubKeyObj, sigBytes);
}
