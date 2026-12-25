import { ESLint } from 'eslint'
import { describe, expect, it } from 'vitest'

// Guards of the failure class "mail or tokens reach the DOM or storage": the
// lint rules that forbid them must keep firing.
async function messagesFor(code: string): Promise<string[]> {
  const eslint = new ESLint({ cwd: process.cwd() })
  const [result] = await eslint.lintText(code, { filePath: 'src/components/ui.tsx' })
  return (result?.messages ?? [])
    .filter((m) => m.ruleId === 'no-restricted-syntax')
    .map((m) => m.message)
}

describe('security lint rules', { timeout: 60_000 }, () => {
  it('forbid dangerouslySetInnerHTML', async () => {
    const found = await messagesFor(
      'export const A = () => <div dangerouslySetInnerHTML={{ __html: "x" }} />\n',
    )
    expect(found.join()).toContain('dangerouslySetInnerHTML is forbidden')
  })

  it('forbid innerHTML and outerHTML', async () => {
    expect(
      (await messagesFor('export const f = (e: Element) => { e.innerHTML = "x" }\n')).join(),
    ).toContain('innerHTML')
    expect((await messagesFor('export const f = (e: Element) => e.outerHTML\n')).join()).toContain(
      'outerHTML',
    )
  })

  it('forbid errors whose message the console would not show', async () => {
    const found = await messagesFor('export const f = () => { throw new Error("x") }\n')

    expect(found.join()).toContain('userError')
  })

  it('forbid localStorage and sessionStorage', async () => {
    expect(
      (await messagesFor('export const f = () => localStorage.getItem("t")\n')).join(),
    ).toContain('localStorage')
    expect(
      (await messagesFor('export const f = () => sessionStorage.setItem("t", "x")\n')).join(),
    ).toContain('sessionStorage')
    expect(
      (await messagesFor('export const f = () => window.localStorage.getItem("t")\n')).join(),
    ).toContain('localStorage')
  })
})
