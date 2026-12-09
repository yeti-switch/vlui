// Copy buttons: copy text, then say so on the button for a moment.
//
// navigator.clipboard exists only in a secure context, so vlui served over
// plain http has none, and writeText can be refused. Then the text is selected
// instead, and the button asks for Ctrl+C.
import { ref } from 'vue'

export function useCopy() {
  // The key of the button to label, and what to label it.
  const copied = ref('')
  const failed = ref('')
  let timer: ReturnType<typeof setTimeout> | undefined

  function mark(which: typeof copied, key: string) {
    clearTimeout(timer)
    copied.value = failed.value = ''
    which.value = key
    timer = setTimeout(() => (copied.value = failed.value = ''), 1500)
  }

  async function copy(key: string, text: string, el?: HTMLElement | null) {
    try {
      if (!navigator.clipboard) throw new Error('no clipboard')
      await navigator.clipboard.writeText(text)
      mark(copied, key)
    } catch {
      if (el) window.getSelection()?.selectAllChildren(el)
      mark(failed, key)
    }
  }

  function label(key: string, idle: string) {
    if (copied.value === key) return 'Copied'
    if (failed.value === key) return 'Press Ctrl+C'
    return idle
  }

  return { copy, label }
}
