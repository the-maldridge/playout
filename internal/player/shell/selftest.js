// selftest.js runs position.js against position_vectors.json, the vectors
// proto.Position in Go is tested against too. It shows a table, sets the
// title to PASS or FAIL (for a headless browser to read), and, when served
// by the player, reports the result as a "selftest" event.
(function () {
  'use strict';
  var base = location.pathname.replace(/shell\/[^/]*$/, '');

  function report(pass, total, failed) {
    document.title = pass ? 'PASS' : 'FAIL';
    document.getElementById('summary').textContent =
      (pass ? 'PASS' : 'FAIL') + ': ' + (total - failed.length) + ' of ' + total + ' vectors';
    fetch(base + 'event', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ type: 'selftest', pass: pass, total: total, failed: failed })
    }).catch(function () {});
  }

  fetch('position_vectors.json').then(function (r) { return r.json(); }).then(function (file) {
    var body = document.querySelector('#results tbody');
    var failed = [];
    file.cases.forEach(function (c) {
      var items = c.durs.map(function (d) { return { dur_ms: d }; });
      var got = window.PlayoutPosition({ epoch_ms: c.epoch_ms, items: items }, c.now);
      var ok = got.idx === c.idx && got.offset === c.offset;
      if (!ok) {
        failed.push(c.name);
      }
      var tr = document.createElement('tr');
      [c.name, '(' + got.idx + ', ' + got.offset + ')', '(' + c.idx + ', ' + c.offset + ')', ok ? 'PASS' : 'FAIL']
        .forEach(function (text, i) {
          var td = document.createElement('td');
          td.textContent = text;
          if (i === 3) {
            td.className = ok ? 'pass' : 'fail';
          }
          tr.appendChild(td);
        });
      body.appendChild(tr);
    });
    report(failed.length === 0 && file.cases.length > 0, file.cases.length, failed);
  }).catch(function (e) {
    report(false, 0, ['could not run: ' + e]);
  });
})();
