import express, { Request, Response, NextFunction } from "express"
import config from "./config"
import { initBucket } from "./storage/minio"
import { originTracingMiddleware } from "./middleware/tracing"
import uploadRouter from "./routes/upload"
import fetchRouter from "./routes/fetch"
import deleteRouter from "./routes/delete"
import adminRouter from "./routes/admin"
import signRouter from "./routes/sign"
import { closePublisher } from "./invalidation/publisher";
import { closeVersions } from "./versioning/versions";
import {
  getOriginFetchCount,
  resetOriginFetchCount,
} from "./testing/originFetchCounter"

import { pingPublisher } from "./invalidation/publisher"
import { checkBucket } from "./storage/minio"
const app = express()
let isShuttingDown = false



app.use((req: Request, res: Response, next: NextFunction) => {
  if (isShuttingDown) {
    res.setHeader("Connection", "close")
    res.status(503).json({ error: "Service Unavailable: Origin is shutting down" })
    return
  }
  next()
})

app.use(originTracingMiddleware)
app.use(express.json())

app.use(uploadRouter)
app.use(fetchRouter)
app.use(deleteRouter)
app.use(adminRouter)
app.use(signRouter)

app.get("/health", async (req, res) => {
  if (isShuttingDown) {
    res.status(503).send("origin shutting down")
    return
  }

  try {

    const redisStatus = await pingPublisher()

    if (redisStatus !== "PONG") {
      throw new Error("Redis is unavailable")
    }

    const bucketExists = await checkBucket()

    if (!bucketExists) {
      throw new Error("MinIO bucket does not exist")
    }

    return res.status(200).json({
      status: "ready",
      redis: "connected",
      minio: "connected",
    })
  } catch (error) {
    console.error("Origin readiness check failed:", error)

    return res.status(503).json({
      status: "not_ready",
      message: "Redis or MinIO is unavailable",
    })
  }

})




async function start() {
  await initBucket()

  const server = app.listen(config.port, () => {
    console.log(`Origin server running on port ${config.port}`)
  })

  function gracefulShutdown(signal: string) {
    console.log(`Received ${signal}. Initiating graceful shutdown for origin...`)
    isShuttingDown = true

    server.close(async () => {
      try {
        await Promise.all([
          closePublisher(),
          closeVersions(),
        ])

        console.log("Redis connections closed successfully.")
        process.exit(0)
      } catch (error) {
        console.error("Error closing Redis connections:", error)
        process.exit(1)
      }
    })
  }

  process.on("SIGTERM", () => gracefulShutdown("SIGTERM"))
  process.on("SIGINT", () => gracefulShutdown("SIGINT"))
}

start()
