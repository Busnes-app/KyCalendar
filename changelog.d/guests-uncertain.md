Fixed

- Hosted: when saving an event with guests got no clear answer and the next try was refused, for example for too many
  requests, saving it once more sends the same request again. Before, it could add the event and invite guests twice.
