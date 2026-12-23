(function () {
  var d = document.getElementById("add");
  if (!d) return;
  function open() { if (d.showModal && !d.open) d.showModal(); else d.setAttribute("open", ""); }
  function close() { if (d.close) d.close(); else d.removeAttribute("open"); }
  document.getElementById("add-open").addEventListener("click", open);
  document.getElementById("add-close").addEventListener("click", close);
  if (d.hasAttribute("open")) { d.removeAttribute("open"); open(); } // re-opened after a validation error
})();
