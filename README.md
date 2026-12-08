# GosSIP

GosSIP is a standalone SIP/RTP edge service written in Go. It sits between telco SIP trunks and internal products (such as the Agency dialler and the MagickVoice AI calls engine), speaking SIP and RTP to the trunks and a REST control API, signed HTTP callbacks and a media WebSocket to each product, so that every product can treat it as "one more carrier".
