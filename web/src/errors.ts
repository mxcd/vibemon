// What the server said when it refused: the reason it gives in a field (the domain's own words,
// review round 1, finding 13), else its message.
import { ApiError } from './api/runtime'

export function reasonOf(error: unknown): string {
  if (error instanceof ApiError) {
    const reasons = Object.values(error.fields).filter((reason) => reason !== '')
    if (reasons.length > 0) return reasons.join('; ')
    return error.message
  }
  return error instanceof Error ? error.message : String(error)
}
