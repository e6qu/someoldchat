import { fragment, overlays } from './workspace';

export default { title: 'Dialogs' };

function dialog(id) {
  return {
    render: () => {
      const holder = document.createElement('template');
      holder.innerHTML = overlays[id] || fragment('dialog#' + id);
      holder.content.firstElementChild.open = true;
      return holder.innerHTML;
    },
  };
}

export const JumpToConversation = dialog('conversation-switcher');
export const KeyboardShortcuts = dialog('keyboard-help');
export const Preferences = dialog('preferences');
export const SetStatus = dialog('status-dialog');
export const CreateChannel = dialog('create-channel');
export const InsertLink = dialog('composer-link-dialog');
export const CodeSnippet = dialog('composer-snippet-dialog');
export const ScheduleMessage = dialog('composer-schedule-dialog');
export const JumpToDate = dialog('jump-dialog');
export const ForwardMessage = dialog('forward-message-dialog');
export const ConfirmDeletion = dialog('delete-message-dialog');
export const ConversationDetails = dialog('conversation-details');
export const EmojiPicker = { render: () => overlays['emoji-picker'] };
