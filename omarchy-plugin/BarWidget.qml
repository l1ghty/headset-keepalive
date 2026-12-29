import QtQuick
import qs.Commons
import qs.Commons as Commons
import qs.Ui

BarWidget {
  id: root
  moduleName: "l1ght.headset-keepalive"
  implicitWidth: button.implicitWidth
  implicitHeight: button.implicitHeight

  readonly property var service: bar && bar.shell ? bar.shell.serviceFor(moduleName) : null
  property bool on: service ? service.on : false
  property bool failed: service ? service.failed : false
  property bool popupOpen: false

  function close() { popupOpen = false }

  Translations { id: strings; directory: Qt.resolvedUrl("i18n") }

  WidgetButton {
    id: button
    anchors.fill: parent
    bar: root.bar
    text: root.on ? "󰋋" : "󰟎"
    dimmed: !root.on
    active: root.on && root.failed
    tooltipText: strings.t(!root.on ? "tooltip.off" : root.failed ? "tooltip.failed" : "tooltip.on")
    onPressed: function(mouseButton) {
      if (mouseButton === Qt.RightButton) root.popupOpen = !root.popupOpen
      else if (mouseButton === Qt.LeftButton && root.service) root.service.toggle()
    }
  }

  PopupCard {
    id: popup
    anchorItem: root
    bar: root.bar
    owner: root
    open: root.popupOpen
    contentWidth: popup.fittedContentWidth(column.implicitWidth)
    contentHeight: popup.fittedContentHeight(column.implicitHeight)

    Column {
      id: column
      spacing: Style.space(14)

      Text {
        textFormat: Text.PlainText
        text: strings.t("title")
        color: Commons.Color.popups.text
        font.family: Style.font.family
        font.pixelSize: Style.font.subtitle
        font.bold: true
      }

      Repeater {
        model: ["interval", "length", "volume", "threshold"]

        Column {
          id: row
          required property string modelData
          readonly property var choices: root.service ? root.service.choices[modelData] : []
          readonly property string unit: modelData === "interval" || modelData === "length" ? "unit.seconds" : "unit.decibels"
          spacing: Style.space(6)

          Text {
            textFormat: Text.PlainText
            text: strings.t("setting." + row.modelData)
            color: Commons.Color.popups.text
            font.family: Style.font.family
            font.pixelSize: Style.font.body
          }
          // Five choices per line, so the card stays narrow.
          Repeater {
            model: Math.ceil(row.choices.length / 5)

            ButtonGroup {
              required property int index
              foreground: Commons.Color.popups.text
              background: Commons.Color.popups.background
              options: row.choices.slice(index * 5, index * 5 + 5).map(function(value) {
                return { value: String(value), label: strings.t(row.unit).arg(Commons.I18n.formatNumber(value, value % 1 ? 1 : 0)) }
              })
              value: root.service ? String(root.service.settings[row.modelData]) : ""
              onChanged: function(value) { root.service.change(row.modelData, Number(value)) }
            }
          }
        }
      }

      Button {
        text: strings.t("reset")
        onClicked: if (root.service) root.service.reset()
      }
    }
  }
}
