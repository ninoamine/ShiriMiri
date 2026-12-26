// Remember which side-menu groups (PaaS, Environments) the user collapsed.
document.querySelectorAll("aside details.grp[data-key]").forEach(function (d) {
  var k = "shirimiri.menu." + d.dataset.key;
  try {
    if (localStorage.getItem(k) === "closed") d.open = false;
  } catch (e) {}
  d.addEventListener("toggle", function () {
    try {
      localStorage.setItem(k, d.open ? "open" : "closed");
    } catch (e) {}
  });
});
