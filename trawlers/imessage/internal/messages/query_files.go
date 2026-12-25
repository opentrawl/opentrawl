package messages

import _ "embed"

//go:embed queries/update/handles.sql
var extractHandlesSQL string

//go:embed queries/update/chats.sql
var extractChatsSQL string

//go:embed queries/update/participants.sql
var extractParticipantsSQL string

//go:embed queries/update/chat_messages.sql
var extractChatMessagesSQL string

//go:embed queries/update/messages.sql
var extractMessagesSQL string
