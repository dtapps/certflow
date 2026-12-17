const EDITABLE_SELECTOR = 'input, textarea, [contenteditable="true"], [contenteditable=""]'
const NATIVE_CONTEXT_SELECTOR = `${EDITABLE_SELECTOR}, .selectable-text`

function isContextAllowed(target: EventTarget | null): boolean {
  return target instanceof Element && !!target.closest(NATIVE_CONTEXT_SELECTOR)
}

export function installNativeBehavior(): void {
  document.addEventListener('contextmenu', (e) => {
    if (!isContextAllowed(e.target)) e.preventDefault()
  })

  document.addEventListener('auxclick', (e) => {
    if (e.button === 1) e.preventDefault()
  })

  document.addEventListener('dragstart', (e) => e.preventDefault())
  document.addEventListener('dragover', (e) => e.preventDefault())
  document.addEventListener('drop', (e) => e.preventDefault())

  document.addEventListener(
    'wheel',
    (e) => {
      if (e.ctrlKey || e.metaKey) e.preventDefault()
    },
    { passive: false },
  )
}
