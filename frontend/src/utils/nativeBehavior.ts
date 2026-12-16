const EDITABLE_SELECTOR = 'input, textarea, [contenteditable="true"], [contenteditable=""]'

function isEditable(target: EventTarget | null): boolean {
  return target instanceof Element && !!target.closest(EDITABLE_SELECTOR)
}

export function installNativeBehavior(): void {
  document.addEventListener('contextmenu', (e) => {
    if (!isEditable(e.target)) e.preventDefault()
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
