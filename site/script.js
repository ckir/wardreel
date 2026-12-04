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


const clock = document.getElementById('cv-clock');
if (clock) {
  const pad = (n) => String(n).padStart(2, '0');
  const tick = () => {
    const d = new Date();
    clock.textContent = `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  };
  tick();
  setInterval(tick, 1000);
}
