import type { BatchUploadItem } from '@/infrastructure/batch-file-uploader'
import type { FileUploader } from './python-runner'

export async function uploadPythonOutputs(
  items: BatchUploadItem[],
  upload: FileUploader,
  report: (message: string) => void
): Promise<string[]> {
  if (items.length === 0) {
    return []
  }
  try {
    const results = await upload(items)
    const failed: string[] = []
    for (const result of results) {
      if (result.status === 'error') {
        failed.push(result.relativePath!)
        report(
          `Failed to upload output file ${result.relativePath}: ${result.error}`
        )
      }
    }
    return failed
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error)
    report(`Failed to upload output files: ${message}`)
    return items.map(item => item.relativePath!)
  }
}
