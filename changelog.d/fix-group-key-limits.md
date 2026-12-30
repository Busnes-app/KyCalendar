Fixed

- Multi-tenant: when a member leaves a group, the next key of each calendar shared with that group may use the
  room that is kept for taking access away, as after a removal from the calendar itself. A calendar that belongs
  to a group now has the same limits on key data as the group: one for all of it, and half of that for one
  person. One additive migration (71). Records of an older server are counted too, so servers can be updated one
  after the other.
