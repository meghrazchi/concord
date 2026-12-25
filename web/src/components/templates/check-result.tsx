'use client'

import { MessageFrame } from '@/components/message-frame'
import { Card, Notice } from '@/components/ui'
import type { TemplateCheck } from '@/lib/content-types'

/** What the API rendered: subject, variables, content rules and the message. */
export function CheckResult({ title, check }: { title: string; check: TemplateCheck }) {
  const required = check.required_variables ?? []
  const missing = check.missing_variables ?? []
  const findings = check.lint?.findings ?? []
  return (
    <Card title={title}>
      <p className="mb-2">
        <strong>Subject:</strong> {check.subject ?? ''}
      </p>
      {required.length > 0 ? (
        <p className="mb-2 text-sm text-neutral-700">Required variables: {required.join(', ')}.</p>
      ) : null}
      {missing.length > 0 ? (
        <p className="mb-2 text-sm text-neutral-700">
          Placeholders shown for missing variables: {missing.join(', ')}.
        </p>
      ) : null}
      {check.lint ? (
        <Notice title={`Content check: ${check.lint.verdict} (score ${String(check.lint.score)})`}>
          {findings.length === 0 ? (
            <p>No findings.</p>
          ) : (
            <ul className="list-disc pl-5">
              {findings.map((finding) => (
                <li key={finding.rule}>
                  {finding.summary} {finding.fix}
                </li>
              ))}
            </ul>
          )}
        </Notice>
      ) : null}
      {check.html ? (
        <MessageFrame html={check.html} title={title} />
      ) : (
        <pre className="whitespace-pre-wrap">{check.text}</pre>
      )}
    </Card>
  )
}
