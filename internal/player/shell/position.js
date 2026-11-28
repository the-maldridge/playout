// position.js: which playlist item is on screen at a server time, and how far
// into it. A line-for-line port of proto.Position in Go; the vectors in
// position_vectors.json are the contract both are tested against.
//
// playlist is the wire form: {epoch_ms, items: [{dur_ms, ...}]}. Times are
// milliseconds since the Unix epoch, which JS numbers hold exactly (they
// are far below 2^53).
(function (global) {
  'use strict';

  function position(playlist, nowMS) {
    var items = (playlist && playlist.items) || [];
    var total = 0;
    for (var i = 0; i < items.length; i++) {
      if (items[i].dur_ms > 0) {
        total += items[i].dur_ms;
      }
    }
    if (total <= 0) {
      return { idx: 0, offset: 0 };
    }
    // Before the epoch wraps backwards through the cycle, as in Go.
    var t = (nowMS - (playlist.epoch_ms || 0)) % total;
    if (t < 0) {
      t += total;
    }
    for (var j = 0; j < items.length; j++) {
      var d = items[j].dur_ms;
      if (d <= 0) {
        continue;
      }
      if (t < d) {
        return { idx: j, offset: t };
      }
      t -= d;
    }
    return { idx: 0, offset: 0 }; // unreachable: t < total
  }

  global.PlayoutPosition = position;
})(window);
