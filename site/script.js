document.querySelectorAll('button[data-copy]').forEach((btn) => {
  btn.addEventListener('click', async () => {
    const status = document.getElementById('copy-status');
    try {
      await navigator.clipboard.writeText(btn.dataset.copy);
      btn.textContent = 'Copied';
      if (status) status.textContent = 'Command copied to clipboard';
    } catch {
      btn.textContent = 'Press Ctrl+C';
      if (status) status.textContent = 'Copy failed; select the command and copy it manually';
    }
    setTimeout(() => { btn.textContent = 'Copy'; }, 1800);
  });
});
