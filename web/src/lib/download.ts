/** Saves data the page already holds as a file, without sending it anywhere. */
export function saveFile(name: string, data: Blob): void {
  const url = URL.createObjectURL(data)
  const link = document.createElement('a')
  link.href = url
  link.download = name
  link.click()
  // The click reads the URL before this task ends.
  setTimeout(() => {
    URL.revokeObjectURL(url)
  }, 0)
}
