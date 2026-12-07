import { Router, Request, Response, NextFunction } from "express"
import multer from "multer"
import { putVersionObject } from "../storage/minio"
import { pushVersion } from "../versioning/versions"
import { publishPurge } from "../invalidation/publisher"

const router = Router()

const MAX_UPLOAD_MB = parseInt(process.env.MAX_UPLOAD_SIZE_MB || "50", 10)
const upload = multer({
  storage: multer.memoryStorage(),
  limits: {
    fileSize: MAX_UPLOAD_MB * 1024 * 1024,
  },
})

router.post(
  "/upload",
  (req: Request, res: Response, next: NextFunction) => {
    upload.single("file")(req, res, (err: any) => {
      if (err instanceof multer.MulterError && err.code === "LIMIT_FILE_SIZE") {
        res.status(413).json({ error: `File exceeds ${MAX_UPLOAD_MB}MB upload limit` })
        return
      }
      if (err) {
        res.status(400).json({ error: err.message || "Invalid upload" })
        return
      }
      next()
    })
  },
  async (req: Request, res: Response) => {
    if (!req.file) {
      res.status(400).json({ error: "No file uploaded" })
      return
    }

    const { originalname, buffer, mimetype } = req.file
    const fileKey = req.body?.key || originalname

    try {
      const timestamp = await putVersionObject(fileKey, buffer, mimetype)
      console.log(`File ${fileKey} uploaded to MinIO with version timestamp ${timestamp}`)
      await pushVersion(fileKey, timestamp)
      await publishPurge(fileKey)
      res.json({ message: "File uploaded and purge published", key: fileKey, version: timestamp })
    } catch (err) {
      console.error("Upload error:", err)
      res.status(500).json({ error: "Failed to upload file" })
    }
  }
)

export default router
