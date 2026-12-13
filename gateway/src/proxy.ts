import { Request, Response } from "express"
import axios, { AxiosError } from "axios"
import { detectRegion, pickEdge } from "./router"
import { randomUUID } from "crypto"
import { TraceContext } from "./tracing"

const EDGE_TIMEOUT_MS = 5000

async function fetchWithRetry(
  req: Request,
  region: string,
  traceId: string,
  attempt = 0
): Promise<{ data: Buffer; headers: Record<string, string>; status: number; region: string }> {
  const edgeURL = pickEdge(region)

  if (!edgeURL) throw new Error("NO_EDGE_AVAILABLE")

  const filepath = (req.params as any).filepath || ""
  const queryIndex = req.url.indexOf("?")
  const queryString = queryIndex !== -1 ? req.url.slice(queryIndex) : ""
  const targetURL = `${edgeURL}/file/${filepath}${queryString}`

  const forwardHeaders: Record<string, string> = {
    "x-forwarded-for": req.ip || "",
    "x-original-region": region,
    "X-Request-ID": traceId,
    "X-Trace-ID": traceId,
  }
  if (req.headers["range"]) {
    forwardHeaders["Range"] = String(req.headers["range"])
  }
  if (req.headers["if-none-match"]) {
    forwardHeaders["If-None-Match"] = String(req.headers["if-none-match"])
  }

  try {
    const response = await axios.get(targetURL, {
      responseType: "arraybuffer",
      timeout: EDGE_TIMEOUT_MS,
      headers: forwardHeaders,
      validateStatus: (status) => (status >= 200 && status < 300) || status === 304,
    })

    return {
      data: response.data,
      headers: response.headers as Record<string, string>,
      status: response.status,
      region,
    }
  } catch (err) {
    const axiosErr = err as AxiosError

    if (axiosErr.response?.status === 404) throw new Error("FILE_NOT_FOUND")
    if (axiosErr.response?.status === 403) throw new Error("FORBIDDEN")
    if (axiosErr.response?.status === 416) {
      const rangeErr: any = new Error("RANGE_NOT_SATISFIABLE")
      rangeErr.contentRange = axiosErr.response.headers?.["content-range"]
      throw rangeErr
    }

    if (attempt < 2) {
      console.warn(`Edge ${region} failed (attempt ${attempt + 1}), trying fallback...`)
      const fallbackRegion = getFallbackRegion(region, attempt + 1)
      if (fallbackRegion) return fetchWithRetry(req, fallbackRegion, traceId, attempt + 1)
    }

    throw new Error("EDGE_FAILED")
  }
}

function getFallbackRegion(region: string, skip: number): string | null {
  const chains: Record<string, string[]> = {
    IN: ["IN", "GB", "US"],
    GB: ["GB", "US", "IN"],
    US: ["US", "GB", "IN"],
  }
  const chain = chains[region] || chains["IN"]
  return chain[skip] || null
}

const PASSTHROUGH_HEADERS: Array<[string, string]> = [
  ["x-version", "X-Version"],
  ["etag", "ETag"],
  ["x-cache-tier", "X-Cache-Tier"],
  ["content-range", "Content-Range"],
  ["accept-ranges", "Accept-Ranges"],
  ["x-image-optimized", "X-Image-Optimized"],
  ["x-signed", "X-Signed"],
  ["x-signed-expires", "X-Signed-Expires"],
  ["x-edge-timing", "X-Edge-Timing"],
  ["x-origin-timing", "X-Origin-Timing"],
  ["x-origin-source", "X-Origin-Source"],
  ["x-edge-status", "X-Edge-Status"],
  ["warning", "Warning"],
]

export async function proxyRequest(req: Request, res: Response) {
  const traceCtx = (req as any).traceContext as TraceContext | undefined
  const startTime = traceCtx?.startTime ?? Date.now()
  const traceId = traceCtx?.traceId || randomUUID()

  if (req.path.includes("..") || req.path.includes("//")) {
    res.status(400).json({ error: "invalid path" })
    return
  }

  const region = detectRegion(req)
  const fullPath = req.originalUrl || req.url
  console.log(`[${new Date().toISOString()}] ${req.method} ${fullPath} | region=${region} | traceID=${traceId} | ip=${req.ip}`)

  try {
    const { data, headers, status, region: servedBy } = await fetchWithRetry(req, region, traceId)

    const latency = Date.now() - startTime
    res.set("X-Trace-ID", traceId)
    res.set("X-Edge-Region", servedBy)
    res.set("X-Cache", headers["x-cache"] || "UNKNOWN")
    res.set("X-Response-Time", `${latency}ms`)
    res.set("X-Gateway-Timing", `${latency}ms`)

    for (const [src, dst] of PASSTHROUGH_HEADERS) {
      if (headers[src]) {
        res.set(dst, headers[src])
      }
    }

    const timingParts = [`gateway=${latency}ms`]
    if (headers["x-edge-timing"]) timingParts.push(`edge=${headers["x-edge-timing"]}`)
    if (headers["x-origin-timing"]) timingParts.push(`origin=${headers["x-origin-timing"]}`)
    res.set("X-Trace-Timing", timingParts.join(", "))

    res.set("Cache-Control", headers["cache-control"] || (req.query.v ? "public, max-age=31536000, immutable" : "public, max-age=3600"))
    res.set("X-Content-Type-Options", "nosniff")
    res.set("X-Frame-Options", "DENY")

    console.log(`[OK] ${fullPath} | region=${servedBy} | latency=${latency}ms | cache=${headers["x-cache"]} | traceID=${traceId}`)

    if (status === 304) {
      res.status(304).end()
      return
    }

    res.set("Content-Type", headers["content-type"] || "application/octet-stream")
    res.status(status).send(data)
  } catch (err: any) {
    const latency = Date.now() - startTime

    if (err.message === "FILE_NOT_FOUND") {
      res.status(404).json({ error: "file not found" })
      return
    }
    if (err.message === "FORBIDDEN") {
      res.status(403).json({ error: "invalid or expired signed URL" })
      return
    }
    if (err.message === "RANGE_NOT_SATISFIABLE") {
      if (err.contentRange) {
        res.set("Content-Range", err.contentRange)
      }
      res.status(416).json({ error: "requested range not satisfiable" })
      return
    }
    if (err.message === "NO_EDGE_AVAILABLE") {
      res.status(502).json({ error: "no edge nodes available" })
      return
    }

    console.error(`[502] ${req.path} failed | latency=${latency}ms | traceID=${traceId}`)
    res.status(502).json({ error: "edge request failed" })
  }
}
