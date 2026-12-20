'use server'

import { revalidatePath } from 'next/cache'

import { adminFetch } from '@/lib/admin-api'

export type ClassifyState = { error?: string; ok?: string }

/**
 * classifyRecord assigns a category, and — when the operator chose "tender" —
 * runs the promotion that puts the record through the real tender pipeline.
 *
 * Promotion can legitimately fail (the issuing organisation may not be in the
 * directory yet); that is reported back instead of leaving a half-promoted
 * record behind, because the API wraps both writes and only promotes on success.
 */
export async function classifyRecord(_prev: ClassifyState, formData: FormData): Promise<ClassifyState> {
  const id = String(formData.get('record_id') ?? '')
  const category = String(formData.get('category') ?? '')
  if (!id || !category) return { error: 'Pick a category first.' }

  try {
    await adminFetch(`/admin/extraction/records/${id}/classify`, {
      method: 'POST',
      body: JSON.stringify({ category }),
    })
    if (category === 'tender') {
      const promoted = await adminFetch<{ public_code?: string; notes?: string[] }>(
        `/admin/extraction/records/${id}/promote`,
        { method: 'POST', body: JSON.stringify({}) },
      )
      revalidatePath('/admin/extraction')
      return {
        ok: promoted.public_code
          ? `Promoted to ${promoted.public_code}`
          : 'Promoted to the tender directory',
      }
    }
    revalidatePath('/admin/extraction')
    return { ok: `Classified as ${category.replace('_', ' ')}` }
  } catch (err) {
    return { error: err instanceof Error ? err.message : 'Could not classify that record.' }
  }
}
