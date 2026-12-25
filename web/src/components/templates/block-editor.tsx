'use client'

import { useState } from 'react'
import { TextAreaField } from '@/components/form-controls'
import { Button, Field } from '@/components/ui'
import { type Block, type BlockKind, blockLabels, newBlock } from '@/lib/blocks'

export interface KeyedBlock extends Block {
  key: number
}

let lastKey = 0
export const keyed = (block: Block): KeyedBlock => ({ ...block, key: (lastKey += 1) })

const kinds = Object.keys(blockLabels) as BlockKind[]

function BlockFields({
  block,
  name,
  onChange,
}: {
  block: KeyedBlock
  name: string
  onChange: (change: Partial<Block>) => void
}) {
  if (block.kind === 'divider' || block.kind === 'spacer') return null
  const isLinked = block.kind === 'button' || block.kind === 'image'
  return (
    <>
      {block.kind === 'text' ? (
        <TextAreaField
          label={`${name} text`}
          value={block.text}
          onChange={(e) => {
            onChange({ text: e.target.value })
          }}
        />
      ) : (
        <Field
          label={block.kind === 'image' ? `${name} description` : `${name} text`}
          value={block.text}
          onChange={(e) => {
            onChange({ text: e.target.value })
          }}
        />
      )}
      {isLinked ? (
        <Field
          label={`${name} address`}
          value={block.url}
          onChange={(e) => {
            onChange({ url: e.target.value })
          }}
          hint="A full https address, or a Liquid placeholder."
        />
      ) : null}
    </>
  )
}

/** A list of blocks, reordered with buttons so it works without a pointer. */
export function BlockEditor({
  blocks,
  onChange,
}: {
  blocks: readonly KeyedBlock[]
  onChange: (blocks: KeyedBlock[]) => void
}) {
  const [announcement, setAnnouncement] = useState('')
  const move = (index: number, to: number) => {
    const next = [...blocks]
    const [block] = next.splice(index, 1)
    if (!block) return
    next.splice(to, 0, block)
    onChange(next)
    setAnnouncement(`${blockLabels[block.kind]} block moved to position ${String(to + 1)}.`)
  }
  return (
    <fieldset className="mb-3">
      <legend className="mb-2 text-sm font-medium text-neutral-900">Blocks</legend>
      <ol className="space-y-3">
        {blocks.map((block, index) => {
          const name = `Block ${String(index + 1)}`
          return (
            <li key={block.key} className="rounded-md border border-neutral-300 p-3">
              <div className="mb-2 flex flex-wrap items-center gap-2">
                <strong className="mr-auto text-sm">
                  {name}: {blockLabels[block.kind]}
                </strong>
                <Button
                  disabled={index === 0}
                  onClick={() => {
                    move(index, index - 1)
                  }}
                >
                  Up<span className="sr-only"> {name.toLowerCase()}</span>
                </Button>
                <Button
                  disabled={index === blocks.length - 1}
                  onClick={() => {
                    move(index, index + 1)
                  }}
                >
                  Down<span className="sr-only"> {name.toLowerCase()}</span>
                </Button>
                <Button
                  onClick={() => {
                    onChange(blocks.filter((other) => other.key !== block.key))
                  }}
                >
                  Remove<span className="sr-only"> {name.toLowerCase()}</span>
                </Button>
              </div>
              <BlockFields
                block={block}
                name={name}
                onChange={(change) => {
                  onChange(
                    blocks.map((other) =>
                      other.key === block.key ? { ...other, ...change } : other,
                    ),
                  )
                }}
              />
            </li>
          )
        })}
      </ol>
      <div className="mt-3 flex flex-wrap gap-2">
        {kinds.map((kind) => (
          <Button
            key={kind}
            onClick={() => {
              onChange([...blocks, keyed(newBlock(kind))])
            }}
          >
            Add {blockLabels[kind].toLowerCase()}
          </Button>
        ))}
      </div>
      <p role="status" className="sr-only">
        {announcement}
      </p>
    </fieldset>
  )
}
