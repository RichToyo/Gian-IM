import type {
  GianImCursorStore,
  GianImKeyStore,
  StoredDeviceCredentials,
} from './contract.js';

/** In-memory `GianImKeyStore` suitable for tests, headless scripts, and embedding. */
export class MemoryKeyStore implements GianImKeyStore {
  private credentials: StoredDeviceCredentials | null;

  public constructor(initial?: StoredDeviceCredentials | null) {
    this.credentials = initial ? { ...initial } : null;
  }

  public async load(): Promise<StoredDeviceCredentials | null> {
    return this.credentials ? { ...this.credentials } : null;
  }

  public async save(credentials: StoredDeviceCredentials): Promise<void> {
    this.credentials = { ...credentials };
  }

  public async clear(): Promise<void> {
    this.credentials = null;
  }
}

/** In-memory `GianImCursorStore` for tracking the last processed monotonic `seq`. */
export class MemoryCursorStore implements GianImCursorStore {
  private lastSeq: number;

  public constructor(initialSeq = 0) {
    this.lastSeq = Math.max(0, Math.floor(initialSeq));
  }

  public async loadLastSeq(): Promise<number> {
    return this.lastSeq;
  }

  public async saveLastSeq(seq: number): Promise<void> {
    if (Number.isFinite(seq) && seq > this.lastSeq) {
      this.lastSeq = Math.floor(seq);
    }
  }
}
