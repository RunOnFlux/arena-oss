// Before anything is drawn: the reader's own choice of light or dark, if they made one, and that there is JavaScript.
document.documentElement.classList.add("js");
try {
  const theme = localStorage.getItem("theme");
  if (theme === "light" || theme === "dark") document.documentElement.dataset.theme = theme;
} catch {} // storage is off: the system's
