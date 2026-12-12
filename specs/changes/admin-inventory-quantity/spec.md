# Admin inventory quantity editing

Status: done

## Problem Statement

Administrators can inspect and delete a player's inventory items, but cannot correct the quantity on an existing stack. They must delete and regrant the item, which changes the instance and is inconvenient for correcting inventory records.

## Solution

The inventory and equipment view lets an administrator set the quantity of a stackable item instance. The change is queued for the game server, validated against the owning player and item category, reflected in storage and pushed to online sessions. Each accepted change is audited.

## User Stories

1. As an administrator, I can set a stack quantity to a positive integer from the player inventory view.
2. Non-stackable items, missing instances, and instances belonging to another player are left unchanged.

## Implementation Decisions

- Add authenticated admin endpoint and queue operation in `internal/admin` and `internal/gameserver`.
- Reuse the existing stackability definition, item field update helper, and online item update push.
- No schema or protocol change. Existing clients receive the normal item update.
- Revert by removing the endpoint, UI action, and queue operation.

## Testing Decisions

- Verify quantity field and stored quantity through the gameserver command seam, including non-stackable items and ownership mismatch.
- Verify endpoint input bounds and authenticated route behavior.
- Expected quantity is the literal requested positive integer, reflected both in item fields and stored qty.

## Out of Scope

- Changing quantity for non-stackable items or splitting one stack into multiple instances.

## Further Notes

- [事实] Admin changes to player items are delivered through the shared queue and online refresh is handled in `internal/gameserver/mailbox.go`.
- [事实] Stackability is determined by item definition category and `setStackCount` updates both item fields and stored quantity.
