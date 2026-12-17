// stateTone colors a member's index state. A member reports "ready" or
// "building" (pkg/index StateBuilding). The directory adds "unreported".
// There is no "failed". Any other word is one this engine does not produce.
//
// ready        ordinary text
// unreported   subdued: silence is expected (a capped heartbeat, or an
//              index that is not open), not a fault
// building     in progress: expected, and the index does not answer yet
// anything else  loud: news, not a healthy state

export function stateTone(state) {
  if (state === 'ready') return 'text-midnight-text-body'
  if (state === 'unreported') return 'text-midnight-text-subdued'
  if (state === 'building') return 'text-midnight-info-bright'
  return 'text-midnight-danger-bright'
}
