import fs from 'node:fs'
import path from 'node:path'
import { DatabaseSync } from 'node:sqlite'
import { fileURLToPath } from 'node:url'
import type { D1Database, D1PreparedStatement, D1Result, Env, ExecutionContext, R2Bucket, R2ObjectBody } from '../env.ts'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
export const MIGRATIONS_DIR = path.resolve(__dirname, '..', '..', 'migrations')

export function listMigrationFiles(): string[] {
  return fs
    .readdirSync(MIGRATIONS_DIR)
    .filter((name) => name.endsWith('.sql'))
    .sort()
    .map((name) => path.join(MIGRATIONS_DIR, name))
}

export function applyMigrations(db: DatabaseSync, files = listMigrationFiles()): void {
  for (const file of files) {
    db.exec(fs.readFileSync(file, 'utf8'))
  }
}

function assertAllowedD1SQL(sql: string): void {
  const up = sql.trim().toUpperCase()
  for (const kw of ['BEGIN', 'COMMIT', 'ROLLBACK', 'SAVEPOINT', 'RELEASE SAVEPOINT']) {
    if (up.startsWith(kw)) {
      throw new Error(`D1 forbids explicit transaction keyword: ${kw}`)
    }
  }
  if (up.includes('_CF_')) {
    throw new Error('D1 forbids access to _cf_ internal tables')
  }
}

export const D1_MAX_BIND_PARAMS = 100

export class MockD1Database implements D1Database {
  db: DatabaseSync
  rttCount = 0
  statementCount = 0
  maxBindParams = 0
  strictBindLimit = true

  constructor(applyInit = true) {
    this.db = new DatabaseSync(':memory:')
    if (applyInit) {
      applyMigrations(this.db)
    }
  }

  resetMetrics(): void {
    this.rttCount = 0
    this.statementCount = 0
    this.maxBindParams = 0
  }

  recordBindParams(count: number): void {
    if (count > this.maxBindParams) this.maxBindParams = count
    if (this.strictBindLimit && count > D1_MAX_BIND_PARAMS) {
      throw new Error(`D1_ERROR: too many SQL variables (${count} > ${D1_MAX_BIND_PARAMS})`)
    }
  }

  prepare(query: string): D1PreparedStatement {
    assertAllowedD1SQL(query)
    return new MockD1Statement(this, query, [])
  }

  async batch<T = Record<string, unknown>>(statements: D1PreparedStatement[]): Promise<D1Result<T>[]> {
    this.rttCount++
    const out: D1Result<T>[] = []
    this.db.exec('SAVEPOINT aota_batch')
    try {
      for (const s of statements) {
        const ms = s as MockD1Statement
        out.push(ms.executeInBatch<T>())
      }
      this.db.exec('RELEASE SAVEPOINT aota_batch')
    } catch (err) {
      this.db.exec('ROLLBACK TO SAVEPOINT aota_batch')
      this.db.exec('RELEASE SAVEPOINT aota_batch')
      throw err
    }
    return out
  }

  async exec(query: string): Promise<{ count: number; duration: number }> {
    assertAllowedD1SQL(query)
    this.db.exec(query)
    return { count: 1, duration: 0 }
  }
}

class MockD1Statement implements D1PreparedStatement {
  owner: MockD1Database
  db: DatabaseSync
  query: string
  values: unknown[]

  constructor(owner: MockD1Database, query: string, values: unknown[]) {
    this.owner = owner
    this.db = owner.db
    this.query = query
    this.values = values
  }

  bind(...values: unknown[]): D1PreparedStatement {
    const norm = values.map((v) => {
      if (typeof v === 'boolean') return v ? 1 : 0
      if (v === undefined) return null
      return v
    })
    return new MockD1Statement(this.owner, this.query, norm)
  }

  executeInBatch<T = Record<string, unknown>>(): D1Result<T> {
    this.owner.recordBindParams(this.values.length)
    this.owner.statementCount++
    const stmt = this.db.prepare(this.query)
    if (stmt.columns().length > 0) {
      const rows = stmt.all(...(this.values as [])) as T[]
      const plain = rows.map((r) => ({ ...(r as Record<string, unknown>) }) as T)
      return { success: true, results: plain, meta: { changes: 0, last_row_id: 0 } }
    }
    const info = stmt.run(...(this.values as []))
    return {
      success: true,
      results: [],
      meta: { changes: Number(info.changes), last_row_id: Number(info.lastInsertRowid) },
    }
  }

  async all<T = Record<string, unknown>>(): Promise<D1Result<T>> {
    this.owner.rttCount++
    this.owner.recordBindParams(this.values.length)
    this.owner.statementCount++
    const stmt = this.db.prepare(this.query)
    const rows = stmt.all(...(this.values as [])) as T[]
    const plain = rows.map((r) => ({ ...(r as Record<string, unknown>) }) as T)
    return { success: true, results: plain, meta: { changes: 0, last_row_id: 0 } }
  }

  async first<T = Record<string, unknown>>(colName?: string): Promise<T | null> {
    this.owner.rttCount++
    this.owner.recordBindParams(this.values.length)
    this.owner.statementCount++
    const stmt = this.db.prepare(this.query)
    const row = stmt.get(...(this.values as [])) as Record<string, unknown> | undefined
    if (!row) return null
    if (colName) return (row[colName] ?? null) as T | null
    return { ...row } as T
  }

  async raw<T = unknown[]>(): Promise<T[]> {
    const res = await this.all<Record<string, unknown>>()
    return (res.results ?? []).map((r) => Object.values(r) as T)
  }

  async run<T = Record<string, unknown>>(): Promise<D1Result<T>> {
    this.owner.rttCount++
    this.owner.recordBindParams(this.values.length)
    this.owner.statementCount++
    const stmt = this.db.prepare(this.query)
    if (/\bRETURNING\b/i.test(this.query)) {
      const rows = stmt.all(...(this.values as [])) as T[]
      return { success: true, results: rows.map((r) => ({ ...(r as Record<string, unknown>) }) as T), meta: { changes: rows.length, last_row_id: 0 } }
    }
    const info = stmt.run(...(this.values as []))
    return {
      success: true,
      results: [],
      meta: { changes: Number(info.changes), last_row_id: Number(info.lastInsertRowid) },
    }
  }
}

export class MockR2Bucket implements R2Bucket {
  objects = new Map<string, { data: Uint8Array; contentType?: string; etag: string }>()
  deleteCalls = 0
  getCalls = 0

  async get(
    key: string,
    options?: { range?: { offset?: number; length?: number; suffix?: number }; onlyIf?: { etagDoesNotMatch?: string } },
  ): Promise<R2ObjectBody | null> {
    this.getCalls++
    const entry = this.objects.get(key)
    if (!entry) return null
    if (options?.onlyIf?.etagDoesNotMatch && options.onlyIf.etagDoesNotMatch === entry.etag) {
      return {
        size: entry.data.length,
        etag: entry.etag,
        httpEtag: entry.etag,
        httpMetadata: { contentType: entry.contentType },
      } as unknown as R2ObjectBody
    }
    let slice = entry.data
    if (options?.range) {
      const start = options.range.offset ?? 0
      const end = options.range.length !== undefined ? start + options.range.length : entry.data.length
      slice = entry.data.slice(start, end)
    }
    return {
      body: new ReadableStream({
        start(controller) {
          controller.enqueue(slice)
          controller.close()
        },
      }),
      size: entry.data.length,
      etag: entry.etag,
      httpEtag: entry.etag,
      httpMetadata: { contentType: entry.contentType },
      async arrayBuffer() {
        return slice.buffer.slice(slice.byteOffset, slice.byteOffset + slice.byteLength)
      },
    }
  }

  async put(
    key: string,
    value: ReadableStream<Uint8Array> | ArrayBuffer | ArrayBufferView | string | Blob,
    options?: { httpMetadata?: { contentType?: string } },
  ): Promise<void> {
    let data: Uint8Array
    if (typeof value === 'string') {
      data = new TextEncoder().encode(value)
    } else if (value instanceof Uint8Array) {
      data = new Uint8Array(value)
    } else if (value instanceof ArrayBuffer) {
      data = new Uint8Array(value)
    } else if (ArrayBuffer.isView(value)) {
      data = new Uint8Array(value.buffer.slice(value.byteOffset, value.byteOffset + value.byteLength))
    } else {
      data = new Uint8Array(await new Response(value as BodyInit).arrayBuffer())
    }
    let hash = 2166136261
    for (let i = 0; i < data.length; i++) {
      hash ^= data[i]
      hash = Math.imul(hash, 16777619) >>> 0
    }
    const etag = `"mock-${data.length}-${hash.toString(16)}"`
    this.objects.set(key, { data, contentType: options?.httpMetadata?.contentType, etag })
  }

  async delete(keys: string | string[]): Promise<void> {
    this.deleteCalls++
    for (const k of Array.isArray(keys) ? keys : [keys]) {
      this.objects.delete(k)
    }
  }

  async head(key: string): Promise<{ size: number; etag: string } | null> {
    const entry = this.objects.get(key)
    if (!entry) return null
    return { size: entry.data.length, etag: entry.etag }
  }
}

export function createMockEnv(overrides: Partial<Env> = {}): {
  env: Env
  db: MockD1Database
  bucket: MockR2Bucket
  ctx: ExecutionContext
  waitAll: () => Promise<void>
} {
  const db = new MockD1Database(true)
  const bucket = new MockR2Bucket()
  const pending: Promise<unknown>[] = []
  const ctx: ExecutionContext = {
    waitUntil(p: Promise<unknown>) {
      pending.push(p)
    },
    passThroughOnException() {},
  }
  const env: Env = {
    DB: db,
    BUCKET: bucket,
    ASSETS: {
      async fetch(input) {
        const u = new URL(typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url)
        return new Response(`<html><body>SPA:${u.pathname}</body></html>`, {
          status: 200,
          headers: { 'Content-Type': 'text/html' },
        })
      },
    },
    PRIMARY_DOMAIN: 'https://ota.example.com',
    ORGANIZATION: 'AOTA Test',
    PRIVATE_S3: 'true',
    ADMIN_TOKEN: 'admin-token-secret',
    ...overrides,
  }
  return {
    env,
    db,
    bucket,
    ctx,
    async waitAll() {
      await Promise.all(pending)
      pending.length = 0
    },
  }
}
