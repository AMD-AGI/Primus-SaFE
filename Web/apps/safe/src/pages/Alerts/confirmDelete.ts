import { ElMessage, ElMessageBox } from 'element-plus'
import { referencesOf } from '@/utils/httpStatus'

/**
 * Asks, then deletes. When the interface refuses because something still references the object
 * (409), says what does, so the user knows what to change first. Resolves whether it was deleted.
 */
export const confirmDelete = async (
  what: string,
  name: string,
  del: () => Promise<unknown>,
  consequence = '',
): Promise<boolean> => {
  try {
    await ElMessageBox.confirm(`Delete ${what} ${name}? ${consequence}`.trim(), `Delete ${what}`, {
      confirmButtonText: 'Delete',
      cancelButtonText: 'Cancel',
      type: 'warning',
    })
  } catch {
    return false
  }
  try {
    await del()
  } catch (e) {
    const refs = referencesOf(e)
    if (!refs) throw e
    await ElMessageBox.alert(
      `${name} is still used by ${refs.join(', ') || 'other objects'}. Change them first.`,
      `Cannot delete ${what}`,
      { type: 'warning' },
    )
    return false
  }
  ElMessage.success(`Deleted ${what} ${name}`)
  return true
}
