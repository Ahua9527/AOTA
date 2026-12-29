function isLineSpace(ch: number): boolean {
  if (ch === 32 || ch === 9 || ch === 11 || ch === 12) return true
  if (ch < 0xa0 || (ch >= 0x3001 && ch < 0xfeff)) return false
  return (
    ch === 0xa0
    || ch === 0x3000
    || ch === 0xfeff
    || (ch >= 0x2000 && ch <= 0x200a)
    || ch === 0x1680
    || ch === 0x2028
    || ch === 0x2029
    || ch === 0x202f
    || ch === 0x205f
  )
}

export const changelogLines = (c?: string): string[] =>
  c ? c.split(/\r?\n/).map((l) => l.replace(/^\s*[-*•]\s*/, '').trim()).filter(Boolean) : []

/**
 * Extracts the first non-empty changelog line directly via indexOf('\n') without
 * splitting or running regex replacements across the entire changelog body.
 */
export function firstLine(c?: string): string {
  if (!c) return ''
  const len = c.length
  let start = 0
  while (start < len) {
    let end = c.indexOf('\n', start)
    if (end === -1) end = len
    let lineEnd = end
    if (lineEnd > start && c.charCodeAt(lineEnd - 1) === 13) lineEnd--

    let i = start
    while (i < lineEnd && isLineSpace(c.charCodeAt(i))) i++
    if (i < lineEnd) {
      const ch = c.charCodeAt(i)
      if (ch === 45 || ch === 42 || ch === 8226) {
        i++
        while (i < lineEnd && isLineSpace(c.charCodeAt(i))) i++
      }
    }

    let j = lineEnd
    while (j > i && isLineSpace(c.charCodeAt(j - 1))) j--
    if (i < j) return c.slice(i, j)

    start = end + 1
  }
  return ''
}
